package acp

import (
	"encoding/json"
	"testing"

	"github.com/futurelastic/muster/internal/opencodeperm"
)

// muster #976: a pre-approved session's configuration holds every entry a
// pre-approved session of this runtime is given, whichever driver writes it, and
// the outside of its folder. A session that is not pre-approved holds none.
func TestSessionConfig_ThePermissionBlock(t *testing.T) {
	block := func(preApproved bool) map[string]json.RawMessage {
		raw, err := sessionConfig("file:///guard.js", preApproved, "")
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Permission map[string]json.RawMessage `json:"permission"`
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
		return cfg.Permission
	}
	want := opencodeperm.PreApproved()
	want["external_directory"] = map[string]string{"*": "allow"}
	// The two that were missing here, said outright: an edit of the shared list
	// that drops one is a change of what nobody is asked.
	for _, name := range []string{"read", "doom_loop"} {
		if want[name] == nil {
			t.Fatalf("the pre-approved list has no %q", name)
		}
	}
	// Both sides as JSON, where the keys of a map are in order.
	got, err := json.Marshal(block(true))
	if err != nil {
		t.Fatal(err)
	}
	var written map[string]any
	if err := json.Unmarshal(got, &written); err != nil {
		t.Fatal(err)
	}
	got, _ = json.Marshal(written)
	raw, _ := json.Marshal(want)
	var expected map[string]any
	if err := json.Unmarshal(raw, &expected); err != nil {
		t.Fatal(err)
	}
	if raw, _ = json.Marshal(expected); string(got) != string(raw) {
		t.Errorf("a pre-approved session is given %s, want %s", got, raw)
	}
	if got := block(false); len(got) != 0 {
		t.Errorf("an ordinary session is given %v", got)
	}
}
