package driver

import (
	"context"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// An event about no session reaches every stream: a filter names sessions, and one that
// watches a single session still has to hear that its account refuses work. What a stream
// is told first comes before anything that is published.
func TestFanout_AnEventAboutNoSession(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	var f Fanout
	ev := func(kind fleet.EventKind) fleet.Event { return fleet.Event{Kind: kind} }
	streams := map[string]EventStream{
		"open":        f.Subscribe(SubscribeFilter{}, ev("first")),
		"one session": f.Subscribe(SubscribeFilter{Sessions: []string{"other"}}, ev("first")),
		"a folder":    f.Subscribe(SubscribeFilter{CwdPrefix: "/elsewhere"}, ev("first")),
	}
	f.Publish("s", "/here", ev("of a session"))
	f.PublishAll(ev("of the machine"))
	for name, s := range streams {
		want := []fleet.EventKind{"first", "of the machine"}
		if name == "open" {
			want = []fleet.EventKind{"first", "of a session", "of the machine"}
		}
		for _, kind := range want {
			if got, err := s.Next(ctx); err != nil || got.Kind != kind {
				t.Errorf("%s: heard %q and %v, want %q", name, got.Kind, err, kind)
			}
		}
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}
	f.PublishAll(ev("after the close")) // to nobody
}
