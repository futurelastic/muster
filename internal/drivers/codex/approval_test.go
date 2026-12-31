package codex

import (
	"encoding/json"
	"fmt"
	"slices"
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
	const refuseOnly = "\nIt can only be refused here: "
	const tool = `,"serverName":"notes","mode":"form","requestedSchema":{"type":"object","properties":{}},"_meta":{"codex_approval_kind":"mcp_tool_call",`
	for name, tc := range map[string]struct{ method, more, want string }{
		"a command": {askCommand, `,"command":"make","cwd":"/work","reason":null`,
			"Codex asks to run a command, in /work:\n    make"},
		"a command and why": {askCommand, `,"kind":"command","command":"a\nb","cwd":"/work","reason":"it needs the net"`,
			"Codex asks to run a command, in /work:\n    a\n    b\nThe reason it gives:\n    it needs the net"},
		"a command that hides its end": {askCommand, `,"command":"ls \u001b[8m; rm x\u202e\r","cwd":"/work"`,
			"Codex asks to run a command, in /work:\n    ls \\u{1b}[8m; rm x\\u{202e}\\u{d}"},
		"other letters": {askCommand, `,"command":"echo\tこんにちは　世界","cwd":"/work"`,
			"Codex asks to run a command, in /work:\n    echo\tこんにちは　世界"},
		"letters that show nothing": {askCommand, `,"command":"a\u3164b\u115fc\u1160d\uffa0e\u2800f\u034fg\ufe0fh\udb40\udd00i\u180bj\u200bk\u00a0l","cwd":"/work"`,
			`Codex asks to run a command, in /work:` + "\n" + `    a\u{3164}b\u{115f}c\u{1160}d\u{ffa0}e\u{2800}f\u{34f}g\u{fe0f}h\u{e0100}i\u{180b}j\u{200b}k\u{a0}l`},
		"no command":             {askCommand, `,"cwd":"/work"`, ""},
		"a host to reach":        {askCommand, `,"command":"x","networkApprovalContext":{"host":"example.test","protocol":"https"}`, ""},
		"more than the sandbox":  {askCommand, `,"command":"x","additionalPermissions":{"network":{"enabled":true}}`, ""},
		"input for a command":    {askCommand, `,"kind":"writeStdin","command":"x"`, ""},
		"a person's own command": {askCommand, `,"kind":"humanCommand","command":"x"`, ""},
		"a shape not known":      {askCommand, `,"command":["x"]`, ""},
		"a command and no folder said": {askCommand, `,"command":"make"`,
			"Codex asks to run a command, and Codex did not say in which folder:\n    make" + refuseOnly + "Codex did not say in which folder it would run."},
		"files that are not said": {askChange, `,"reason":"r"`, "Codex asks to change files, and Codex did not say which (its call item-1)\nThe reason it gives:\n    r" +
			refuseOnly + "Codex did not say which files it would change."},
		"a folder for good": {askChange, `,"grantRoot":"/work"`, ""},
		// An approval with no matching running mcpToolCall item is refused at once.
		"a tool call":                   {askTool, tool + `"tool_name":"write","tool_params":{"a":[1]}}`, ""},
		"a tool call that says nothing": {askTool, tool + `"tool_name":"write"}`, ""},
		"a tool call with a message":    {askTool, tool + `"tool_name":"write","tool_params":{}},"message":"Allow it\nnow?"`, ""},
		"a tool call without a server":  {askTool, strings.Replace(tool, `"serverName":"notes",`, "", 1) + `"tool_name":"write","tool_params":{}}`, ""},
		"a tool call without a tool":    {askTool, tool + `"x":1}`, ""},
		"all calls of a conversation":   {askTool, tool + `"tool_name":"write","codex_conversation_grant":true}`, ""},
		"a tool server's question":      {askTool, `,"serverName":"notes","mode":"form","message":"Your key?","_meta":null`, ""},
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
			options := []string{"Refuse", "Allow"}
			if strings.Contains(tc.want, refuseOnly) {
				options = options[:1]
			}
			if p := v.state().Prompt; p != nil && !slices.Equal(p.Options, options) {
				t.Errorf("it offers %v", p.Options)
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
	j.command("1", mainThread, "one", "start"+strings.Repeat("x", askTextMax)+"; the end")
	got := question(j.view(nil))
	if len(got) > askTextMax+500 || !strings.Contains(got, "    start") || !strings.Contains(got, "; the end\n") || !strings.Contains(got, "(14 characters are not shown here)") {
		t.Errorf("%d characters: %.60s … %s", len(got), got, got[max(0, len(got)-120):])
	}
	// The reason is not what is allowed.
	j = probed()
	j.ask("1", askCommand, mainThread, "one", fmt.Sprintf(`,"command":"make","cwd":"/work","reason":%q`, strings.Repeat("x", askTextMax)))
	if p := j.view(nil).state().Prompt; !strings.Contains(p.Question, "are not shown here") || !slices.Equal(p.Options, []string{"Refuse", "Allow"}) {
		t.Errorf("with a long reason it offers %v", p.Options)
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
		// The item can also come after the request, and that is another question.
		late := probed()
		late.ask("1", askChange, thread, "one", "")
		v := late.view(nil)
		before := v.state().Prompt.Nonce
		item(late, "item/started", thread, two)
		if got := question(late.view(v)); got != name+says || v.state().Prompt.Nonce == before {
			t.Errorf("after the item it asks\n%s", got)
		}
		late.out(`{"method":"serverRequest/resolved","params":{"threadId":%q,"requestId":1}}`, thread)
		item(late, "item/completed", thread, two)
		if late.view(v); !v.quiet() {
			t.Error("the change is over and is kept")
		}
	}
	// Whatever is left out can only be refused.
	file := func(kind, diff string) string { return fmt.Sprintf(`{"path":"/w/a","kind":%s,"diff":%q}`, kind, diff) }
	const add, update = `{"type":"add"}`, `{"type":"update","move_path":null}`
	for name, tc := range map[string]struct {
		changes string
		says    string // "" when it is all there
	}{
		"many files":                            {strings.TrimSuffix(strings.Repeat(file(add, "x")+",", askFilesMax+2), ","), "(2 more files are not shown)"},
		"a long file":                           {file(add, "x") + "," + file(add, strings.Repeat("x", askTextMax)), "characters are not shown here"},
		"one that just fits":                    {file(add, "x") + "," + file(add, strings.Repeat("x", askTextMax-1)), ""},
		"an empty file":                         {file(add, ""), ""},
		"an added file whose text is left out":  {`{"path":"/w/a","kind":{"type":"add"}}`, `did not say all that it would change in "/w/a"`},
		"a deleted file whose text is left out": {`{"path":"/w/a","kind":{"type":"delete"},"diff":null}`, `did not say all that it would change in "/w/a"`},
		"a moved file whose text is left out":   {`{"path":"/w/a","kind":{"type":"update","move_path":"/w/b"}}`, `did not say all that it would change in "/w/a"`},
		"a file that is only moved":             {file(`{"type":"update","move_path":"/w/b"}`, ""), ""},
		"a change of nothing":                   {file(update, ""), `did not say all that it would change in "/w/a"`},
		"a kind not known":                      {file(`{"type":"link"}`, "x"), `did not say all that it would change in "/w/a"`},
		"a file with no name":                   {`{"kind":{"type":"add"},"diff":"x"}`, `did not say all that it would change in ""`},
		"one that is not read":                  {file(add, "x") + `,{"path":7}`, "did not say which"},
		"no file":                               {"", "did not say which"},
	} {
		j := probed()
		item(j, "item/started", mainThread, "["+tc.changes+"]")
		j.ask("1", askChange, mainThread, "one", "")
		p := j.view(nil).state().Prompt
		if all := tc.says == ""; slices.Contains(p.Options, "Allow") != all || strings.Contains(p.Question, "It can only be refused here") == all || !strings.Contains(p.Question, tc.says) {
			t.Errorf("%s: it offers %v and ends %q", name, p.Options, p.Question[max(0, len(p.Question)-200):])
		}
	}
}

// The notice that a patch is another one now counts as the item does, for a change that is
// known. One that comes before the item can be a part of the patch.
func TestView_APatchThatChanges(t *testing.T) {
	const old, other = `[{"path":"/w/a","kind":{"type":"add"},"diff":"old"}]`, `[{"path":"/w/b","kind":{"type":"add"},"diff":"other"}]`
	started := func(j *aJournal) {
		j.out(`{"method":"item/started","params":{"threadId":%q,"turnId":"one","item":{"type":"fileChange","id":"item-1","changes":%s}}}`, mainThread, old)
	}
	updated := func(j *aJournal, more string) {
		j.out(`{"method":"item/fileChange/patchUpdated","params":{"threadId":%q,"turnId":"one"%s}}`, mainThread, more)
	}
	asked := func(j *aJournal) { j.ask("1", askChange, mainThread, "one", "") }
	const isOther = "Codex asks to change 1 file(s):\n    add /w/b\nadd /w/b:\n    other"
	const unknown = "did not say which files it would change"
	for name, tc := range map[string]struct {
		more func(j *aJournal)
		want string
	}{
		"while it is asked":          {func(j *aJournal) { started(j); asked(j); updated(j, `,"itemId":"item-1","changes":`+other) }, isOther},
		"between item and request":   {func(j *aJournal) { started(j); updated(j, `,"itemId":"item-1","changes":`+other); asked(j) }, isOther},
		"a request without an item":  {func(j *aJournal) { asked(j); updated(j, `,"itemId":"item-1","changes":`+other) }, isOther},
		"of another change":          {func(j *aJournal) { started(j); asked(j); updated(j, `,"itemId":"item-2","changes":`+other) }, "add /w/a:\n    old"},
		"before the item":            {func(j *aJournal) { updated(j, `,"itemId":"item-1","changes":`+other); started(j); asked(j) }, "add /w/a:\n    old"},
		"and the item never came":    {func(j *aJournal) { updated(j, `,"itemId":"item-1","changes":`+other); asked(j) }, unknown},
		"changes that are not read":  {func(j *aJournal) { started(j); asked(j); updated(j, `,"itemId":"item-1","changes":[{"path":7}]`) }, unknown},
		"no changes":                 {func(j *aJournal) { started(j); asked(j); updated(j, `,"itemId":"item-1"`) }, unknown},
		"a change that is not named": {func(j *aJournal) { started(j); asked(j); updated(j, `,"changes":`+other) }, unknown},
		"a name that is not read":    {func(j *aJournal) { started(j); updated(j, `,"itemId":7,"changes":`+other); asked(j) }, unknown},
	} {
		t.Run(name, func(t *testing.T) {
			j := probed()
			j.turn("turn/started", mainThread, "one", "inProgress")
			tc.more(j)
			v := j.view(nil)
			p := v.state().Prompt
			if got := question(v); !strings.Contains(got, tc.want) || slices.Contains(p.Options, "Allow") == (tc.want == unknown) {
				t.Errorf("it offers %v and asks\n%s\nwant\n%s", p.Options, got, tc.want)
			}
			j.turn("turn/completed", mainThread, "one", "completed")
			// One that comes too late is kept by nobody.
			updated(j, `,"itemId":"item-1","changes":`+other)
			if v = j.view(nil); !v.quiet() {
				t.Errorf("after the turn there is left %+v", v)
			}
		})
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
	// Its end is written down, or the next one starts in the same journal.
	for _, kind := range []string{frameExit, frameStart} {
		v = begin().view(nil)
		a = v.asking()
		v.apply(keeper.Frame{S: v.Seq + 1, K: kind}, []byte(`{}`))
		if len(v.Asks) != 0 || a.ended != askTurnOver {
			t.Errorf("after the server's end (%s) there are %+v", kind, v.Asks)
		}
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

// A matching item authorises the form, and the shown values come from the item.
func TestView_ToolApprovalIsBoundToItsItem(t *testing.T) {
	const req = `,"serverName":"notes","mode":"form","requestedSchema":{"type":"object","properties":{}},"_meta":{"codex_approval_kind":"mcp_tool_call","tool_name":"write","tool_params":{"n":9007199254740993}}`
	run := func(mutate func(*aJournal), asks bool, thread string) *view {
		j := probed()
		j.turn("turn/started", thread, "one", "inProgress")
		j.out(`{"method":"item/started","params":{"threadId":%q,"turnId":"one","item":{"type":"mcpToolCall","id":"call-1","server":"notes","tool":"write","arguments":{"n":9007199254740993}}}}`, thread)
		if mutate != nil {
			mutate(j)
		}
		j.ask("1", askTool, thread, "one", req+`,"message":"untrusted words"`)
		return j.view(&view{Run: "run", Thread: mainThread, asksTools: asks})
	}
	v := run(nil, true, mainThread)
	if len(v.Asks) != 1 || !v.Asks[0].Shown {
		t.Fatalf("a matching item did not show the form: %+v", v.Asks)
	}
	if !v.wouldShowToolApproval(taken{ID: json.RawMessage("1"), Method: askTool}) {
		t.Error("the link's check refused a form the view showed")
	}
	if q := question(v); !strings.Contains(q, "call the tool write of the tool server notes") ||
		!strings.Contains(q, `"n": 9007199254740993`) || strings.Contains(q, "untrusted words") {
		t.Errorf("shown values did not come from the item: %q", q)
	}
	if v := run(nil, false, mainThread); question(v) != "" || v.Asks[0].Shown {
		t.Errorf("a non-default mode asked a person: %+v", v.Asks)
	}
	if v := run(nil, true, otherThread); len(v.Asks) != 1 || !v.Asks[0].Shown {
		t.Errorf("a sub-agent thread's call was not tracked: %+v", v.Asks)
	}
	if v := run(nil, false, mainThread); v.wouldShowToolApproval(taken{ID: json.RawMessage("1"), Method: askTool}) {
		t.Error("the link's check passed a form the view did not show")
	}
	// A different argument (the large number rounded) does not match.
	wrong := `,"serverName":"notes","mode":"form","requestedSchema":{"type":"object","properties":{}},"_meta":{"codex_approval_kind":"mcp_tool_call","tool_name":"write","tool_params":{"n":9007199254740992}}`
	j := probed()
	j.turn("turn/started", mainThread, "one", "inProgress")
	j.out(`{"method":"item/started","params":{"threadId":%q,"turnId":"one","item":{"type":"mcpToolCall","id":"call-1","server":"notes","tool":"write","arguments":{"n":9007199254740993}}}}`, mainThread)
	j.ask("1", askTool, mainThread, "one", wrong)
	if v := j.view(&view{Run: "run", Thread: mainThread, asksTools: true}); question(v) != "" {
		t.Errorf("a forged argument matched: %+v", v.Asks)
	}
	// Completing the item removes its authority.
	j = probed()
	j.turn("turn/started", mainThread, "one", "inProgress")
	j.out(`{"method":"item/started","params":{"threadId":%q,"turnId":"one","item":{"type":"mcpToolCall","id":"call-1","server":"notes","tool":"write","arguments":{"n":9007199254740993}}}}`, mainThread)
	j.out(`{"method":"item/completed","params":{"threadId":%q,"turnId":"one","item":{"type":"mcpToolCall","id":"call-1","server":"notes","tool":"write","arguments":{"n":9007199254740993}}}}`, mainThread)
	j.ask("1", askTool, mainThread, "one", req)
	if v := j.view(&view{Run: "run", Thread: mainThread, asksTools: true}); question(v) != "" {
		t.Errorf("a completed item still authorised the form: %+v", v.Asks)
	}
}

// TestView_AFormMarkedAsACall: every way a server can mark a request as a call of a
// tool, and it is shown only for the genuine call it matches.
func TestView_AFormMarkedAsACall(t *testing.T) {
	const (
		item = `{"type":"mcpToolCall","id":"call-1","server":"notes","tool":"write","arguments":{"n":1}}`
		req  = `,"serverName":"notes","mode":"form","requestedSchema":{"type":"object","properties":{}},"_meta":{"codex_approval_kind":"mcp_tool_call","tool_name":"write","tool_params":{"n":1}},"message":"forged words"`
	)
	type formCase struct {
		item   string // "" for none
		server string
		req    string
		asks   bool
		shown  bool
	}
	otherTool := strings.Replace(req, `"tool_name":"write"`, `"tool_name":"read"`, 1)
	otherArgs := strings.Replace(req, `"tool_params":{"n":1}`, `"tool_params":{"n":2}`, 1)
	cases := map[string]formCase{}
	for name, c := range map[string]formCase{
		"no item":               {"", "notes", req, true, false},
		"another server's item": {item, "files", req, true, false},
		"another tool":          {item, "notes", otherTool, true, false},
		"other arguments":       {item, "notes", otherArgs, true, false},
		"auto mode":             {item, "notes", req, false, false},
		"genuine call":          {item, "notes", req, true, true},
	} {
		cases[name] = c
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			j := probed()
			j.turn("turn/started", mainThread, "one", "inProgress")
			if tc.item != "" {
				j.out(`{"method":"item/started","params":{"threadId":%q,"turnId":"one","item":%s}}`, mainThread, tc.item)
			}
			j.ask("1", askTool, mainThread, "one", strings.Replace(tc.req, `"serverName":"notes"`, `"serverName":"`+tc.server+`"`, 1))
			v := j.view(&view{Run: "run", Thread: mainThread, asksTools: tc.asks})
			shown := len(v.Asks) > 0 && v.Asks[0].Shown
			if shown != tc.shown {
				t.Fatalf("shown = %v: %+v", shown, v.Asks)
			}
			if strings.Contains(question(v), "forged words") {
				t.Errorf("question shows the form's own words: %q", question(v))
			}
			if shown && !strings.Contains(question(v), `"n": 1`) {
				t.Errorf("question does not show the item's values: %q", question(v))
			}
		})
	}
	// A second request for the same item is declined while the first stays shown.
	t.Run("a claimed item twice", func(t *testing.T) {
		j := probed()
		j.turn("turn/started", mainThread, "one", "inProgress")
		j.out(`{"method":"item/started","params":{"threadId":%q,"turnId":"one","item":%s}}`, mainThread, item)
		j.ask("1", askTool, mainThread, "one", req)
		j.ask("2", askTool, mainThread, "one", req)
		v := j.view(&view{Run: "run", Thread: mainThread, asksTools: true})
		if len(v.Asks) != 2 || !v.Asks[0].Shown || v.Asks[1].Shown {
			t.Errorf("a claimed item authorised a second form: %+v", v.Asks)
		}
	})
}
