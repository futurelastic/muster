package toolserver

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionenv"
)

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func options() Options {
	return Options{
		Setting:      "test.mcp",
		Runtime:      fleet.RuntimeId("opencode"),
		Markers:      true,
		MaxTimeoutMs: 600000,
	}
}

func commandSetting(t *testing.T, body string) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "srv")
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(exe, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return `{"cards":{"type":"local","command":[` + jsonString(exe) + `]` + body + `}}`
}

func TestMembersRefusesDuplicatesAndNonObjects(t *testing.T) {
	members, err := Members([]byte(`{"a":1,"b":{"c":2}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 2 || members[0].Key != "a" || string(members[1].Value) != `{"c":2}` {
		t.Fatalf("members = %+v", members)
	}
	for _, raw := range []string{`[]`, `"x"`, `{"a":1,"a":2}`, `{"a":1} trailing`, `{"a":`} {
		if _, err := Members([]byte(raw)); err == nil {
			t.Errorf("Members(%q) succeeded; want a refusal", raw)
		}
	}
}

func TestParseReadsLocalAndRemote(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "cards")
	raw := json.RawMessage(`{
		"search":{"type":"remote","url":"https://tools.example/mcp",
			"headers":{"Authorization":"Bearer {env:SEARCH_TOKEN}","X-Key":"{env:SEARCH_KEY}"},
			"timeout":5000,
			"appliesTo":{"agents":["reviewer"],"permissionModes":["default","bypass"]}},
		"cards":{"type":"local","command":[` + jsonString(exe) + `,"--stdio"],
			"environment":{"CARDS_KEY":"{env:CARDS_KEY}"},
			"cwd":` + jsonString(t.TempDir()) + `,"timeout":10000}
	}`)
	set, err := Parse(raw, options())
	if err != nil {
		t.Fatal(err)
	}
	if set.Len() != 2 {
		t.Fatalf("servers = %d, want 2", set.Len())
	}
	cards, search := set.Servers()[0], set.Servers()[1]
	if cards.Name != "cards" || !cards.Local || len(cards.Command) != 2 || cards.TimeoutMs != 10000 {
		t.Errorf("cards = %+v", cards)
	}
	if !reflect.DeepEqual(cards.Creds, []string{"CARDS_KEY"}) {
		t.Errorf("cards creds = %v", cards.Creds)
	}
	if search.Name != "search" || search.Local || search.URL != "https://tools.example/mcp" {
		t.Errorf("search = %+v", search)
	}
	if !reflect.DeepEqual(search.Creds, []string{"SEARCH_KEY", "SEARCH_TOKEN"}) {
		t.Errorf("search creds = %v", search.Creds)
	}
	if !reflect.DeepEqual(search.Scope.Agents, []string{"reviewer"}) ||
		!reflect.DeepEqual(search.Scope.PermissionModes, []string{"default", "bypass"}) {
		t.Errorf("search scope = %+v", search.Scope)
	}
	for _, empty := range []string{``, `null`, ` `, `{}`} {
		set, err := Parse(json.RawMessage(empty), options())
		if err != nil || set.Len() != 0 {
			t.Errorf("Parse(%q) = %d, %v; want none", empty, set.Len(), err)
		}
	}
}

func TestParseRefusals(t *testing.T) {
	exe := jsonString(filepath.Join(t.TempDir(), "x"))
	cases := []struct {
		name, setting, reason string
		opt                   func(*Options)
	}{
		{"not an object", `[]`, "must be an object", nil},
		{"duplicate server", `{"a":{"type":"local","command":[` + exe + `]},"a":{"type":"local","command":[` + exe + `]}}`, "appears twice", nil},
		{"bad name", `{"has space":{"type":"local","command":[` + exe + `]}}`, "not a usable tool server name", nil},
		{"name check", `{"reserved":{"type":"local","command":[` + exe + `]}}`, "belongs elsewhere", func(o *Options) { o.CheckName = func(string) error { return errors.New("belongs elsewhere") } }},
		{"collision after - becomes _", `{"a-b":{"type":"local","command":[` + exe + `]},"a_b":{"type":"local","command":[` + exe + `]}}`, "same after - becomes _", nil},
		{"no type", `{"cards":{"command":[` + exe + `]}}`, `no "type"`, nil},
		{"forbidden key", `{"cards":{"type":"local","command":[` + exe + `],"permission":{}}}`, `"permission" is not accepted`, nil},
		{"key of other kind", `{"cards":{"type":"local","command":[` + exe + `],"url":"https://x.example"}}`, "not a key of a local server", nil},
		{"relative command", `{"cards":{"type":"local","command":["x"]}}`, "absolute path", nil},
		{"substitution in command", `{"cards":{"type":"local","command":["/bin/x","{env:T}"]}}`, "command line", nil},
		{"literal environment", `{"cards":{"type":"local","command":[` + exe + `],"environment":{"K":"literal"}}}`, "not a reference", nil},
		{"owned variable", `{"cards":{"type":"local","command":[` + exe + `],"environment":{"K":"{env:HOME}"}}}`, "a variable", func(o *Options) { o.Owned = func(s string) bool { return s == "HOME" } }},
		{"timeout bounds", `{"cards":{"type":"local","command":[` + exe + `],"timeout":0}}`, `"timeout"`, nil},
		{"markers refused when off", `{"cards":{"type":"local","command":[` + exe + `],"appliesTo":{"markers":["m"]}}}`, `"markers" is not accepted here`, func(o *Options) { o.Markers = false }},
		{"unknown scope key", `{"cards":{"type":"local","command":[` + exe + `],"appliesTo":{"hosts":["a"]}}}`, "is not a key of appliesTo", nil},
		{"scope runtime does not reach", `{"cards":{"type":"local","command":[` + exe + `],"appliesTo":{"runtimes":["codex"]}}}`, "could never apply", nil},
		{"bad permission mode", `{"cards":{"type":"local","command":[` + exe + `],"appliesTo":{"permissionModes":["plan"]}}}`, `not "default" or "bypass"`, nil},
		{"plain http remote", `{"cards":{"type":"remote","url":"http://tools.example/mcp"}}`, "must be https", nil},
		{"query in url", `{"cards":{"type":"remote","url":"https://tools.example/mcp?key=x"}}`, "query string", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opt := options()
			if tc.opt != nil {
				tc.opt(&opt)
			}
			_, err := Parse(json.RawMessage(tc.setting), opt)
			if err == nil {
				t.Fatal("Parse succeeded; want a refusal")
			}
			if !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("error = %q, want %q", err, tc.reason)
			}
		})
	}
}

func TestScopeMatchesAutoAsBypass(t *testing.T) {
	scope := Scope{PermissionModes: []string{"bypass"}}
	auto := fleet.SessionSpec{PermissionMode: string(fleet.PermissionModeAuto)}
	plain := fleet.SessionSpec{}
	if !scope.Matches(fleet.RuntimeId("opencode"), auto) {
		t.Error("auto was not treated as bypass")
	}
	if scope.Matches(fleet.RuntimeId("opencode"), plain) {
		t.Error("a default session matched a bypass-only selector")
	}
	empty := Scope{}
	if empty.Matches(fleet.RuntimeId("opencode"), auto) {
		t.Error("an empty selector matched auto")
	}
}

func TestCheckNeedsCredentialsAndExecutable(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "srv")
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(exe, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	set, err := Parse(json.RawMessage(`{"cards":{"type":"local","command":[`+jsonString(exe)+`],"environment":{"K":"{env:CARDS_KEY}"}}}`), options())
	if err != nil {
		t.Fatal(err)
	}
	s := set.Servers()[0]
	fold := func(s string) string { return s }
	if err := s.Check(nil, map[string]string{"CARDS_KEY": "long-enough"}, fold); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if err := s.Check(map[string]string{"CARDS_KEY": "x"}, map[string]string{"CARDS_KEY": "long-enough"}, fold); err == nil || !strings.Contains(err.Error(), "omit it from the request") {
		t.Errorf("caller-supplied credential: %v", err)
	}
	if err := s.Check(nil, map[string]string{}, fold); err == nil || !strings.Contains(err.Error(), "none of this machine's sessionEnv entries") {
		t.Errorf("missing credential: %v", err)
	}
	if err := s.Check(nil, map[string]string{"CARDS_KEY": "short"}, fold); err == nil || !strings.Contains(err.Error(), "shorter than 8 bytes") {
		t.Errorf("short credential: %v", err)
	}
	if err := os.Remove(exe); err == nil {
		if err := s.Check(nil, map[string]string{"CARDS_KEY": "long-enough"}, fold); err == nil || !strings.Contains(err.Error(), "executable cannot be read") {
			t.Errorf("missing executable: %v", err)
		}
	}
}

func TestCheckNamed(t *testing.T) {
	if err := CheckNamed(nil, nil, nil); err != nil {
		t.Errorf("no names: %v", err)
	}
	if err := CheckNamed([]string{"cards"}, []string{"cards", "search"}, []string{"cards", "search"}); err != nil {
		t.Errorf("chosen name: %v", err)
	}
	if err := CheckNamed([]string{"ghost"}, []string{"cards"}, []string{"cards"}); err == nil || !strings.Contains(err.Error(), "has not configured") {
		t.Errorf("unknown name: %v", err)
	}
	if err := CheckNamed([]string{"search"}, []string{"cards"}, []string{"cards", "search"}); err == nil || !strings.Contains(err.Error(), "does not include this session") {
		t.Errorf("excluded name: %v", err)
	}
}

func TestJudge(t *testing.T) {
	cases := []struct {
		name, want string
		got        Judgement
	}{
		{"cards", "given", Judge("cards", []string{"cards", "search"}, []string{"cards", "search", "wiki"})},
		{"search", "given", Judge("search", []string{"cards", "search"}, []string{"cards", "search", "wiki"})},
		{"wiki", "outside-selector", Judge("wiki", []string{"cards", "search"}, []string{"cards", "search", "wiki"})},
		{"ghost", "not-configured", Judge("ghost", []string{"cards", "search"}, []string{"cards", "search", "wiki"})},
	}
	for _, tc := range cases {
		got := "not-configured"
		switch tc.got {
		case JudgedGiven:
			got = "given"
		case JudgedOutsideSelector:
			got = "outside-selector"
		}
		if got != tc.want {
			t.Errorf("Judge(%q) = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestProgramProblem(t *testing.T) {
	dir := t.TempDir()
	regular := filepath.Join(dir, "srv")
	if err := os.WriteFile(regular, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if reason, err := ProgramProblem(regular); reason != "" || err != nil {
		t.Errorf("executable: (%q, %v), want none", reason, err)
	}
	if reason, err := ProgramProblem(filepath.Join(dir, "missing")); reason != fleet.ReasonToolServerProgramMissing ||
		err == nil || !strings.Contains(err.Error(), "executable cannot be read") {
		t.Errorf("missing: (%q, %v)", reason, err)
	}
	if runtime.GOOS != "windows" {
		notExec := filepath.Join(dir, "plain")
		if err := os.WriteFile(notExec, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if reason, err := ProgramProblem(notExec); reason != fleet.ReasonToolServerProgramNotExecutable ||
			err == nil || !strings.Contains(err.Error(), "not executable") {
			t.Errorf("not executable: (%q, %v)", reason, err)
		}
	}
	if reason, err := ProgramProblem(dir); reason != fleet.ReasonToolServerProgramNotExecutable ||
		err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("directory: (%q, %v)", reason, err)
	}
}

func TestParseScopeKeepsSelectorAxes(t *testing.T) {
	set, err := Parse(json.RawMessage(`{"cards":{"type":"local","command":[`+jsonString(filepath.Join(t.TempDir(), "x"))+`],"appliesTo":{"agents":["reviewer"],"markers":["m"],"runtimes":["opencode"]}}}`), options())
	if err != nil {
		t.Fatal(err)
	}
	if set.Len() != 1 {
		t.Fatalf("servers = %d, want 1", set.Len())
	}
	scope, err := parseScope(json.RawMessage(`{"agents":["reviewer"],"markers":["m"],"runtimes":["opencode"],"permissionModes":["default"]}`), options())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(scope, Scope{
		Scope:           sessionenv.Scope{Agents: []string{"reviewer"}, Markers: []string{"m"}, Runtimes: []string{"opencode"}},
		PermissionModes: []string{"default"},
	}) {
		t.Errorf("scope = %+v", scope)
	}
}
