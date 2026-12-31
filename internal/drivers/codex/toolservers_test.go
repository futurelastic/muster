package codex

import (
	"context"
	"encoding/json"
	"errors"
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
	if !reflect.DeepEqual(ts.masks(map[string]string{"CARDS_KEY": "secret-value"}), []keeper.Mask{{Name: tokenMask, Value: "secret-value"}}) {
		t.Errorf("masks: %+v", ts.masks(map[string]string{"CARDS_KEY": "secret-value"}))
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
	if !errors.As(err, &refused) || !refused.again || refused.kind != fleet.ErrorUnreachable {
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
