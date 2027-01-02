package codex

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/toolserver"
)

func TestCodexToolServersRenderAndMask(t *testing.T) {
	set, err := ParseCodexToolServers([]byte(`{"cards":{"type":"local","command":["/bin/cards","--stdio"],"environment":{"KEY":"{env:CARDS_KEY}"},"timeout":1500}}`))
	if err != nil {
		t.Fatal(err)
	}
	s := set.Servers()[0]
	real, shown, err := renderToolServer(s, map[string]string{"CARDS_KEY": "secret-value"}, "default")
	if err != nil {
		t.Fatal(err)
	}
	if real["default_tools_approval_mode"] != "prompt" || real["startup_timeout_sec"] != 2 {
		t.Errorf("local rendering: %+v", real)
	}
	if got := shown["env"].(map[string]any)["KEY"]; got != masked("CARDS_KEY") || strings.Contains(got.(string), "secret-value") {
		t.Errorf("journal form leaked or did not mask the credential: %v", got)
	}
	if got := real["env"].(map[string]any)["KEY"]; got != "secret-value" {
		t.Errorf("real form lost the credential: %v", got)
	}
	ts := toolServersStart{servers: []toolserver.Server{s}, rendered: map[string]any{s.Name: real}, shown: map[string]any{s.Name: shown},
		env: map[string]string{"PATH": "/session/bin", "LANG": "en_TEST"}}
	ts.withSeatEnv("/seat")
	for _, form := range []map[string]any{ts.rendered, ts.shown} {
		env := form[s.Name].(map[string]any)["env"].(map[string]any)
		if env["HOME"] != "/seat/home" || env["TMPDIR"] != "/seat/tmp" || env["PATH"] != "/session/bin" || env["LANG"] != "en_TEST" {
			t.Errorf("seat/session environment not applied: %+v", env)
		}
	}
	if got := ts.shown[s.Name].(map[string]any)["env"].(map[string]any)["KEY"]; got != masked("CARDS_KEY") {
		t.Errorf("shown env overwritten: %v", got)
	}
	_, approved, err := renderToolServer(s, map[string]string{"CARDS_KEY": "x"}, "bypass")
	if err != nil || approved["default_tools_approval_mode"] != "approve" {
		t.Errorf("bypass mode: %+v, %v", approved, err)
	}
	if got := ts.masks(map[string]string{"CARDS_KEY": "secret-value"}); !reflect.DeepEqual(got, []keeper.Mask{{Name: "CARDS_KEY", Value: "secret-value"}}) {
		t.Errorf("masks: %+v", got)
	}
}

func TestCodexNamedServers(t *testing.T) {
	if err := toolserver.CheckNamed([]string{"cards"}, []string{"cards", "search"}, []string{"cards", "search"}); err != nil {
		t.Error(err)
	}
	if err := toolserver.CheckNamed([]string{"missing"}, []string{"cards"}, []string{"cards"}); err == nil {
		t.Error("a missing named server was accepted")
	}
	if _, err := ParseCodexToolServers([]byte(`{"codex_apps":{"type":"remote","url":"https://x.test"}}`)); err == nil {
		t.Error("reserved codex_apps was accepted")
	}
}

func TestWaitToolServersReadsNamesAndThread(t *testing.T) {
	box := newInbox()
	l := &link{conn: &conn{done: make(chan struct{})}}
	notice := func(name, status, thread string) message {
		raw, _ := json.Marshal(map[string]any{"name": name, "status": status, "threadId": thread})
		return message{Method: "mcpServer/startupStatus/updated", Params: raw}
	}
	box.put(notice("other", "ready", "thread-1"))
	box.put(notice("cards", "ready", "thread-2"))
	box.put(notice("cards", "ready", "thread-1"))
	box.put(notice("search", "ready", ""))
	if err := waitToolServers(context.Background(), l, box, "thread-1", []string{"cards", "search"}); err != nil {
		t.Fatalf("named servers did not report ready: %v", err)
	}

	box = newInbox()
	box.put(notice("cards", "failed", "thread-1"))
	err := waitToolServers(context.Background(), l, box, "thread-1", []string{"cards"})
	var refused *gateError
	if !errors.As(err, &refused) || refused.again || refused.kind != fleet.ErrorUnsupported || !strings.Contains(err.Error(), "cards") {
		t.Fatalf("failed server: %v", err)
	}
}

func TestNewSessionRestoresToolApprovalMode(t *testing.T) {
	rec := record{ID: "thread", Mode: fleet.PermissionModeDefault, View: &view{}}
	if s := newSession("key", rec); !s.view.asksTools {
		t.Error("a restored default session lost the tool approval mode")
	} else {
		s.view.startRun("the first keeper run")
		if !s.view.asksTools {
			t.Error("connecting to the keeper lost the tool approval mode")
		}
	}
	rec.Mode = fleet.PermissionModeAuto
	if s := newSession("key", rec); s.view.asksTools {
		t.Error("an auto session asks a person")
	} else {
		s.view.startRun("another keeper run")
		if s.view.asksTools {
			t.Error("an auto session asks a person after connecting to the keeper")
		}
	}
}

// TestParse_Refusals is the codex.mcp setting: each refusal names what is wrong, and a
// value is never quoted.
func TestParse_Refusals(t *testing.T) {
	exe, _ := json.Marshal(filepath.Join(t.TempDir(), "srv"))
	local := func(name, more string) string {
		return `{"` + name + `":{"type":"local","command":[` + string(exe) + `]` + more + `}}`
	}
	long := strings.Repeat("a", 33)
	cases := []struct {
		name, setting, reason string
	}{
		{"not an object", `[]`, "must be an object"},
		{"duplicate server", `{"cards":{"type":"local","command":[` + string(exe) + `]},"cards":{"type":"local","command":[` + string(exe) + `]}}`, "appears twice"},
		{"bad name", local("has space", ""), "not a usable tool server name"},
		{"long name", local(long, ""), "1 to 32"},
		{"double underscore", local("a__b", ""), "may not contain __"},
		{"muster-sessions prefix", local("muster-sessions-x", ""), "muster-sessions or muster_sessions"},
		{"muster_sessions prefix", local("muster_sessions_x", ""), "muster-sessions or muster_sessions"},
		{"codex_apps", local("codex_apps", ""), "belongs to Codex"},
		{"reserved name", `{"muster-sessions-x":{"type":"local","command":[` + string(exe) + `]}}`, "muster-sessions"},
		{"collision after - becomes _", `{"a-b":{"type":"local","command":[` + string(exe) + `]},"a_b":{"type":"local","command":[` + string(exe) + `]}}`, "same after - becomes _"},
		{"no type", `{"cards":{"command":[` + string(exe) + `]}}`, `no "type"`},
		{"unknown key", local("cards", `,"permission":{}`), `"permission" is not accepted`},
		{"key of other kind", local("cards", `,"url":"https://x.example"`), "not a key of a local server"},
		{"relative command", `{"cards":{"type":"local","command":["x"]}}`, "absolute path"},
		{"substitution in command", `{"cards":{"type":"local","command":["/bin/x","{env:T}"]}}`, "command line"},
		{"literal environment", local("cards", `,"environment":{"K":"literal-value"}`), "not a reference"},
		{"timeout bounds", local("cards", `,"timeout":0`), `"timeout"`},
		{"markers refused", local("cards", `,"appliesTo":{"markers":["m"]}`), `"markers" is not a key of appliesTo`},
		{"unknown scope key", local("cards", `,"appliesTo":{"hosts":["a"]}`), "is not a key of appliesTo"},
		{"scope runtime does not reach", local("cards", `,"appliesTo":{"runtimes":["opencode"]}`), "could never apply"},
		{"bad permission mode", local("cards", `,"appliesTo":{"permissionModes":["plan"]}`), `not "default" or "bypass"`},
		{"plain http remote", `{"cards":{"type":"remote","url":"http://tools.example/mcp"}}`, "must be https"},
		{"query in url", `{"cards":{"type":"remote","url":"https://tools.example/mcp?key=x"}}`, "query string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCodexToolServers(json.RawMessage(tc.setting))
			if err == nil {
				t.Fatal("ParseCodexToolServers succeeded; want a refusal")
			}
			if !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("error = %q, want %q", err, tc.reason)
			}
			if strings.Contains(err.Error(), "literal-value") || strings.Contains(err.Error(), "srv") {
				t.Errorf("the refusal quotes a value or path: %q", err)
			}
		})
	}
	// The setting name appears on every refusal.
	if _, err := ParseCodexToolServers(json.RawMessage(`[]`)); err == nil || !strings.Contains(err.Error(), "codex.mcp") {
		t.Errorf("a refusal does not name codex.mcp: %v", err)
	}
}
