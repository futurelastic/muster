package sessioncred

import (
	"os"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/state"
)

// muster #640: what a record says of the messaging tool is marked connected by
// its own token only, outlives a restart and a rename, and is never read off an
// earlier session of the name.
func TestTheToolMarkStaysWithItsOwnSession(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(st)
	if err != nil {
		t.Fatal(err)
	}
	const rt = fleet.RuntimeId("fake")
	mint := func(id string, mark ToolMark) (*Pending, string) {
		t.Helper()
		p, err := s.Mint(rt)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Bind(id); err != nil {
			t.Fatal(err)
		}
		p.NoteTool(mark)
		token, err := os.ReadFile(p.Path())
		if err != nil {
			t.Fatal(err)
		}
		return p, string(token)
	}
	first := time.Unix(1000, 0)
	old, oldToken := mint("a", ToolMark{URL: "u"})
	old.Keep()
	s.Retain(rt, []fleet.Session{{SessionRef: fleet.SessionRef{ID: "a"}, StartedAt: &first}}, time.Now())

	// A create still running for the same name is the newer holder, and the
	// settled record of another start time is never read for it.
	second := time.Unix(2000, 0)
	running, token := mint("a", ToolMark{Absent: "why"})
	if m, ok := s.ToolOf(rt, "a", second); !ok || m.Absent != "why" {
		t.Fatalf("while the create runs = %+v %v", m, ok)
	}
	if m, ok := s.ToolOf(rt, "a", first); !ok || m.URL != "u" || m.Connected {
		t.Fatalf("the earlier session = %+v %v", m, ok)
	}
	running.Drop()
	if m, ok := s.ToolOf(rt, "a", second); ok {
		t.Fatalf("an earlier session's record was read for a later one: %+v", m)
	}

	// Another token marks nothing here, and one given no tool stays unmarked.
	s.ToolConnected(token)
	s.ToolConnected(tokenPrefix + "nobody")
	if m, _ := s.ToolOf(rt, "a", first); m.Connected {
		t.Fatal("another token marked the record")
	}
	s.ToolConnected(oldToken)
	s.Rename(rt, "a", "b", time.Now())

	again, err := Open(st)
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := again.ToolOf(rt, "b", first); !ok || !m.Connected || m.URL != "u" {
		t.Fatalf("after a rename and a restart = %+v %v", m, ok)
	}
}
