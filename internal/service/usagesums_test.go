package service

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/state"
)

// muster #891: a runtime that knows only the size of the context reports no
// sums. The four keys are left out of the wire form, live and closed, and stay
// out after the closed record has been through the state directory.
func TestUsageSums_AContextOnlySessionIsServedWithoutThem(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewWithState("test-machine", st)
	if err != nil {
		t.Fatal(err)
	}
	d := newUsageDriver()
	srv := usageServer(t, svc, d)
	sess := newSession(t, srv)

	at := time.Date(2026, 1, 1, 0, 0, 5, 0, time.UTC)
	d.mu.Lock()
	s := d.sessions[sess.ID]
	s.State.Usage = &fleet.Usage{
		Source: fleet.ConfidenceObserved, AsOf: at,
		Context: &fleet.ContextSize{Tokens: 142000, At: at},
	}
	d.sessions[sess.ID] = s
	d.mu.Unlock()
	d.onClose[sess.ID] = fleet.ClosedUsage{Source: fleet.ConfidenceObserved, AsOf: at}

	_, _, body := listLocal(t, srv, "")
	wantKeys(t, "a live session's state.usage", usageKeys(t, body, "state", "usage"), "asOf", "context", "source")

	closeSession(t, srv, sess.ID)
	_, body = listClosed(t, srv, "")
	wantKeys(t, "a closed session's usage", usageKeys(t, body, "usage"), "asOf", "source")

	st2, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc2, err := NewWithState("test-machine", st2)
	if err != nil {
		t.Fatal(err)
	}
	_, body = listClosed(t, usageServer(t, svc2, newUsageDriver()), "")
	wantKeys(t, "a closed session's usage after a restart", usageKeys(t, body, "usage"), "asOf", "source")
}

// usageKeys is the sorted keys of the object at path in a listing's only item.
func usageKeys(t *testing.T, body []byte, path ...string) []string {
	t.Helper()
	var col struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(body, &col); err != nil || len(col.Items) != 1 {
		t.Fatalf("want one item, got %s (%v)", body, err)
	}
	obj := col.Items[0]
	for _, p := range path {
		next, ok := obj[p].(map[string]any)
		if !ok {
			t.Fatalf("no %q object in %s", p, body)
		}
		obj = next
	}
	var keys []string
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func wantKeys(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s has keys %v, want exactly %v", what, got, want)
	}
}
