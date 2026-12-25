package tmux

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/compat"
)

// muster #749: only a request that carries the hook's text in the `user` role,
// and nowhere else, passes F-HOOKROLE.
func TestCompatHookRole_OnlyTheUserRolePasses(t *testing.T) {
	msg := func(role, text string) string {
		return `{"role":"` + role + `","content":[{"type":"text","text":"` + text + `"}]}`
	}
	req := func(system string, messages ...string) string {
		return `{"model":"m","stream":true,"system":"` + system + `","messages":[` + strings.Join(messages, ",") + `]}`
	}
	mark := compatHookRoleMark
	for name, tc := range map[string]struct {
		body string
		want compat.Verdict
	}{
		"user":          {req("s", msg("user", mark)), compat.Passed("")},
		"system role":   {req("s", msg("user", "say ok"), msg("system", mark)), compat.Failed("")},
		"both":          {req("s", msg("user", mark), msg("system", mark)), compat.Failed("")},
		"system prompt": {req(mark, msg("user", mark)), compat.Failed("")},
		"never arrived": {req("s", msg("user", "say ok")), compat.Failed("")},
		"no request":    {"", compat.Errored("")},
	} {
		h := &compatHarness{}
		if tc.body != "" {
			h.ev.hookRole.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/messages", strings.NewReader(tc.body)))
		}
		got := h.evalHookRole()
		got.Detail, tc.want.Detail = "", ""
		if got != tc.want {
			t.Errorf("%s: verdict %+v, want %+v", name, got, tc.want)
		}
	}
}
