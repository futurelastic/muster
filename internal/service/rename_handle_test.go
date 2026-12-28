package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #873: rename of a session with a fixed id on a runtime that still does
// the renaming: the runtime moves its own name and the id stays.

// handleDriver holds each session under a name apart from its id.
type handleDriver struct{ *nameDriver }

func (d *handleDriver) HandleName(id string) (string, bool) {
	d.labelDriver.mu.Lock()
	defer d.labelDriver.mu.Unlock()
	s, ok := d.sessions[id]
	return s.Name, ok
}

func (d *handleDriver) SessionOfHandle(context.Context, string) (string, time.Time, bool) {
	return "", time.Time{}, false
}

func (d *handleDriver) Rename(_ context.Context, _ fleet.Request, ref fleet.SessionRef, to string) (fleet.RenameAck, error) {
	d.labelDriver.mu.Lock()
	defer d.labelDriver.mu.Unlock()
	s := d.sessions[ref.ID]
	s.Name = to
	d.sessions[ref.ID] = s
	return fleet.RenameAck{Accepted: true, ID: ref.ID}, nil
}

func TestHandleRename_TheEventCarriesTheFixedFormAndNothingMoves(t *testing.T) {
	d := &handleDriver{newNameDriver()}
	d.put("k3x9q2m7ab")
	d.labelDriver.mu.Lock()
	s := d.sessions["k3x9q2m7ab"]
	s.Name = "first"
	d.sessions["k3x9q2m7ab"] = s
	d.labelDriver.mu.Unlock()

	svc := New("test-machine")
	if err := svc.RegisterLocalDriver("fake", d); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	srv := httptest.NewServer(NewMux(svc, tokenCfg()))
	t.Cleanup(srv.Close)
	sub, _, _ := svc.events.add(ScopeLocal, driver.SubscribeFilter{}, 0, "")

	code, raw := labelCall(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions/k3x9q2m7ab/rename",
		testToken, map[string]any{"name": "second"}, nil)
	var ack fleet.RenameAck
	if code != http.StatusAccepted || json.Unmarshal(raw, &ack) != nil || ack.ID != "k3x9q2m7ab" {
		t.Fatalf("rename = %d %s", code, raw)
	}

	for {
		select {
		case ev := <-sub.ch:
			if ev.Kind != fleet.EventSessionRenamed {
				continue
			}
			p := ev.Payload.(fleet.SessionRenamed)
			if p.ID != "k3x9q2m7ab" || p.Name != "second" || p.PreviousName != "first" || p.From != "" || p.To != "" {
				t.Errorf("payload = %+v, want the fixed form", p)
			}
			return
		case <-time.After(2 * time.Second):
			t.Fatal("no session.renamed arrived")
		}
	}
}

// A listing that began before a rename took effect must not move the name back.
func TestHandleRename_AStaleListingDoesNotUndoIt(t *testing.T) {
	h := newHistoryStore("test-machine")
	started := time.Unix(1785600000, 0)
	at := &started
	listing := func(name string) []fleet.Session {
		return []fleet.Session{{
			SessionRef: fleet.SessionRef{Machine: "test-machine", ID: "k3x9q2m7ab", Name: name},
			StartedAt:  at,
		}}
	}
	h.observe("tmux", listing("first"), true, h.now(), nil)
	before := h.now()
	time.Sleep(time.Millisecond)
	h.handleRenamed("tmux", "k3x9q2m7ab", "first", "second", at)

	h.observe("tmux", listing("first"), true, before, nil)
	r, ok := h.seenRecipe("tmux", "k3x9q2m7ab")
	if !ok || r.Name != "second" || !slices.Equal(r.PreviousNames, []string{"first"}) {
		t.Fatalf("after a stale listing: name %q previous %q", r.Name, r.PreviousNames)
	}
	// A listing that began afterwards is believed: a rename from outside is seen.
	time.Sleep(time.Millisecond)
	h.observe("tmux", listing("third"), true, h.now(), nil)
	r, _ = h.seenRecipe("tmux", "k3x9q2m7ab")
	if r.Name != "third" || !slices.Equal(r.PreviousNames, []string{"second", "first"}) {
		t.Errorf("after a later listing: name %q previous %q", r.Name, r.PreviousNames)
	}
}
