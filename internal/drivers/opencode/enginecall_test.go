package opencode

import "testing"

// muster #555: the key an engine call is timed under must not grow with the
// number of sessions or messages.
func TestEngineCallNameDropsIdsAndQuery(t *testing.T) {
	for _, c := range []struct{ method, path, want string }{
		{"GET", "/session/ses_abc123/message?limit=5", "opencode.engine GET /session/:id/message"},
		{"POST", "/session/ses_abc123/prompt_async", "opencode.engine POST /session/:id/prompt_async"},
		{"GET", "/session", "opencode.engine GET /session"},
		{"GET", "/global/health", "opencode.engine GET /global/health"},
		{"GET", "/session/ses_abc/message/msg_def", "opencode.engine GET /session/:id/message/:id"},
	} {
		if got := engineCallName(c.method, c.path); got != c.want {
			t.Errorf("%s %s = %q, want %q", c.method, c.path, got, c.want)
		}
	}
}
