package codex

import (
	"fmt"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
)

// The requests of the server alone, on every system: frames in, and the question out.

func (j *aJournal) ask(id, method, thread, turn, more string) {
	j.out(`{"id":%s,"method":%q,"params":{"threadId":%q,"turnId":%q,"itemId":"item-%s"%s}}`, id, method, thread, turn, id, more)
}

func (j *aJournal) command(id, thread, turn, command string) {
	j.ask(id, askCommand, thread, turn, fmt.Sprintf(`,"command":%q,"cwd":"/work"`, command))
}

func question(v *view) string {
	if p := v.state().Prompt; p != nil {
		return strings.Join(p.QuestionLines, "\n")
	}
	return ""
}

// What a request says is what is asked, or it is not shown at all.
func TestView_WhatIsAsked(t *testing.T) {
	const tool = `,"serverName":"notes","mode":"form","requestedSchema":{"type":"object","properties":{}},"_meta":{"codex_approval_kind":"mcp_tool_call",`
	for name, tc := range map[string]struct{ method, more, want string }{
		"a command": {askCommand, `,"command":"make","cwd":"/work","reason":null`,
			"Codex asks to run a command, in /work:\n    make"},
		"a command and why": {askCommand, `,"kind":"command","command":"a\nb","cwd":"/work","reason":"it needs the net"`,
			"Codex asks to run a command, in /work:\n    a\n    b\nThe reason it gives:\n    it needs the net"},
		"a command and no folder": {askCommand, `,"command":"make","cwd":null`,
			"Codex asks to run a command, and Codex did not say in which folder:\n    make"},
		"a command that hides its end": {askCommand, `,"command":"ls \u001b[8m; rm x\u202e\r","cwd":"/work"`,
			"Codex asks to run a command, in /work:\n    ls \\u{1b}[8m; rm x\\u{202e}\\u{d}"},
		"other letters": {askCommand, `,"command":"echo こんにちは　世界","cwd":"/work"`,
			"Codex asks to run a command, in /work:\n    echo こんにちは　世界"},
		"no command":              {askCommand, `,"cwd":"/work"`, ""},
		"a host to reach":         {askCommand, `,"command":"x","networkApprovalContext":{"host":"example.test","protocol":"https"}`, ""},
		"more than the sandbox":   {askCommand, `,"command":"x","additionalPermissions":{"network":{"enabled":true}}`, ""},
		"input for a command":     {askCommand, `,"kind":"writeStdin","command":"x"`, ""},
		"a person's own command":  {askCommand, `,"kind":"humanCommand","command":"x"`, ""},
		"a shape not known":       {askCommand, `,"command":["x"]`, ""},
		"files that are not said": {askChange, `,"reason":"r"`, "Codex asks to change files, and Codex did not say which (its call item-1)\nThe reason it gives:\n    r"},
		"a folder for good":       {askChange, `,"grantRoot":"/work"`, ""},
		"a tool call": {askTool, tool + `"tool_name":"write","tool_params":{"a":[1]}}`,
			"Codex asks to call the tool write of the tool server notes with:\n    {\n      \"a\": [\n        1\n      ]\n    }"},
		"a tool call that says nothing": {askTool, tool + `"tool_name":"write"}`,
			"Codex asks to call the tool write of the tool server notes, and Codex did not say with what"},
		"a tool call without a tool":  {askTool, tool + `"x":1}`, ""},
		"all calls of a conversation": {askTool, tool + `"tool_name":"write","codex_conversation_grant":true}`, ""},
		"a tool server's question":    {askTool, `,"serverName":"notes","mode":"form","message":"Your key?","_meta":null`, ""},
		"one that asks for data": {askTool, `,"serverName":"notes","mode":"form","requestedSchema":{"properties":{"key":{"type":"string"}}},"_meta":{"codex_approval_kind":"mcp_tool_call","tool_name":"write"}`,
			""},
		"a page to open": {askTool, `,"serverName":"notes","mode":"url","_meta":{"codex_approval_kind":"mcp_tool_call","tool_name":"write"}`, ""},
		"a question":     {"item/tool/requestUserInput", `,"questions":[]`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			j := probed()
			j.turn("turn/started", mainThread, "one", "inProgress")
			j.ask("1", tc.method, mainThread, "one", tc.more)
			v := j.view(nil)
			if got := question(v); got != tc.want {
				t.Errorf("it asks\n%s\nwant\n%s", got, tc.want)
			}
			want := fleet.StatusWaitingInput
			if tc.want == "" {
				want = fleet.StatusWorking
			}
			if got := v.state().Status; got != want || len(v.Asks) != 1 || v.Asks[0].Shown != (tc.want != "") {
				t.Errorf("the session is %s with %+v", got, v.Asks)
			}
		})
	}
}

// What is left out of a long text is said, and its end is shown.
func TestView_ALongQuestion(t *testing.T) {
	j := probed()
	j.command("1", mainThread, "one", "start"+strings.Repeat("x", 20000)+"; the end")
	got := question(j.view(nil))
	if len(got) > askTextMax+500 || !strings.Contains(got, "    start") || !strings.HasSuffix(got, "; the end") || !strings.Contains(got, "(12014 characters are not shown here)") {
		t.Errorf("%d characters: %.60s … %s", len(got), got, got[max(0, len(got)-120):])
	}
}

func TestView_AFileChange(t *testing.T) {
	item := func(j *aJournal, method, thread, changes string) {
		j.out(`{"method":%q,"params":{"threadId":%q,"turnId":"one","item":{"type":"fileChange","id":"item-1","changes":%s,"status":"inProgress"}}}`, method, thread, changes)
	}
	const two = `[{"path":"/w/a","kind":{"type":"update","move_path":"/w/b"},"diff":"@@\n-1\n+2"},{"path":"/w/c","kind":{"type":"delete"},"diff":""}]`
	const says = "change 2 file(s):\n    change /w/a and move it to /w/b\n    delete /w/c\nchange /w/a and move it to /w/b:\n    @@\n    -1\n    +2"
	for name, thread := range map[string]string{"Codex asks to ": mainThread, "A sub-agent of the session asks to ": otherThread} {
		j := probed()
		item(j, "item/started", thread, two)
		j.ask("1", askChange, thread, "one", "")
		if got := question(j.view(nil)); got != name+says {
			t.Errorf("it asks\n%s", got)
		}
		// The item can also come after the request, and the nonce is the same.
		late := probed()
		late.ask("1", askChange, thread, "one", "")
		v := late.view(nil)
		before := v.state().Prompt.Nonce
		item(late, "item/started", thread, two)
		if got := question(late.view(v)); got != name+says || v.state().Prompt.Nonce != before {
			t.Errorf("after the item it asks\n%s", got)
		}
		late.out(`{"method":"serverRequest/resolved","params":{"threadId":%q,"requestId":1}}`, thread)
		item(late, "item/completed", thread, two)
		if late.view(v); !v.quiet() {
			t.Error("the change is over and is kept")
		}
	}
	j := probed()
	many := strings.Repeat(`{"path":"/w/a","kind":{"type":"add"},"diff":"x"},`, askFilesMax+2)
	item(j, "item/started", mainThread, "["+strings.TrimSuffix(many, ",")+"]")
	j.ask("1", askChange, mainThread, "one", "")
	if got := question(j.view(nil)); !strings.Contains(got, "(2 more files are not shown)") {
		t.Errorf("it asks\n%s", got)
	}
}

// A request ends with an answer the server took, with its turn, or with the server.
func TestView_HowAnApprovalEnds(t *testing.T) {
	begin := func() *aJournal {
		j := probed()
		j.turn("turn/started", mainThread, "one", "inProgress")
		j.command("0", otherThread, "sub", "first")
		j.command("1", mainThread, "one", "second")
		return j
	}
	for name, tc := range map[string]struct {
		more   func(*aJournal)
		status fleet.Status
		asks   string // what the question that is left holds
	}{
		"both are open": {func(*aJournal) {}, fleet.StatusWaitingInput, "first"},
		"resolved": {func(j *aJournal) {
			j.out(`{"method":"serverRequest/resolved","params":{"threadId":"t","requestId":0}}`)
		}, fleet.StatusWaitingInput, "second"},
		"answered here":              {func(j *aJournal) { j.in(`{"id":0,"result":{"decision":"accept"}}`) }, fleet.StatusWaitingInput, "second"},
		"the turn of the sub-agent":  {func(j *aJournal) { j.turn("turn/completed", otherThread, "sub", "interrupted") }, fleet.StatusWaitingInput, "second"},
		"the turn of the session":    {func(j *aJournal) { j.turn("turn/completed", mainThread, "one", "interrupted") }, fleet.StatusWaitingInput, "first"},
		"another turn of its thread": {func(j *aJournal) { j.turn("turn/completed", otherThread, "older", "completed") }, fleet.StatusWaitingInput, "first"},
		"both answered": {func(j *aJournal) {
			j.in(`{"id":0,"result":{"decision":"accept"}}`)
			j.in(`{"id":1,"result":{"decision":"decline"}}`)
		}, fleet.StatusWorking, ""},
	} {
		t.Run(name, func(t *testing.T) {
			j := begin()
			tc.more(j)
			v := j.view(nil)
			if got := question(v); v.state().Status != tc.status || (tc.asks == "") != (got == "") || !strings.Contains(got, tc.asks) || v.quiet() {
				t.Errorf("the session is %s and asks\n%s", v.state().Status, got)
			}
		})
	}
	v := begin().view(nil)
	a := v.asking()
	v.apply(keeper.Frame{K: frameDrop, Through: v.Seq + 1}, nil)
	if v.state().Status != fleet.StatusUnknown || len(v.Asks) != 0 || a.ended != askLost {
		t.Errorf("after a gap the session is %+v", v.state())
	}
	v = begin().view(nil)
	a = v.asking()
	v.apply(keeper.Frame{S: v.Seq + 1, K: frameExit}, nil)
	if len(v.Asks) != 0 || a.ended != askTurnOver {
		t.Errorf("after the server's end there are %+v", v.Asks)
	}
}

// The server counts its requests from 0 in each process, and the same command can be asked
// about twice.
func TestView_ANonceIsOfOneRequest(t *testing.T) {
	nonce := func(j *aJournal, run string) string {
		return j.view(&view{Run: run, Thread: mainThread}).state().Prompt.Nonce
	}
	one, later := probed(), probed()
	one.command("0", mainThread, "one", "make")
	later.add(frameIn, `{"id":0,"result":{}}`)
	later.command("0", mainThread, "one", "make")
	if nonce(one, "a") != nonce(one, "a") {
		t.Error("the nonce of one request changes")
	}
	if nonce(one, "a") == nonce(one, "b") || nonce(one, "a") == nonce(later, "a") {
		t.Error("two requests have one nonce")
	}
}
