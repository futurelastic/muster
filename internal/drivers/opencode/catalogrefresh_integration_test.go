//go:build !windows

package opencode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #999, against a real runtime of each line: a model added upstream is
// listed and accepted by a create without any session being restarted, and a
// fetch that fails keeps the list. The catalog is served by the test, so nothing
// leaves the machine but what the runtime does at any start. No model is asked
// for anything, and the provider key is not a key.
//
//	FLEET_OPENCODE_INTEGRATION=1 [FLEET_OPENCODE_V1_BIN=<1.19.x>] [FLEET_OPENCODE_V2_BIN=<2.6.6>] \
//	  go test ./internal/drivers/opencode -run '^TestIntegration_ARefreshListsAModelAddedUpstream$' -v

// upstreamCatalog serves a catalog of one provider's models, after a delay long
// enough that a server asked at once would answer from the list in its binary.
type upstreamCatalog struct {
	models atomic.Value // []string
	down   atomic.Bool
}

func (u *upstreamCatalog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	time.Sleep(3 * time.Second)
	if u.down.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	models := map[string]any{}
	for _, id := range u.models.Load().([]string) {
		models[id] = map[string]any{
			"id": id, "name": id, "release_date": "2026-01-01", "attachment": false, "reasoning": false,
			"temperature": true, "tool_call": true, "open_weights": false,
			"limit":      map[string]int{"context": 100000, "output": 4000},
			"modalities": map[string][]string{"input": {"text"}, "output": {"text"}},
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"openrouter": map[string]any{
		"id": "openrouter", "name": "OpenRouter", "env": []string{"OPENROUTER_API_KEY"},
		"npm": "@openrouter/ai-sdk-provider", "api": "https://openrouter.ai/api/v1", "models": models,
	}})
}

func TestIntegration_ARefreshListsAModelAddedUpstream(t *testing.T) {
	v1, v2 := integrationRuntimes(t)
	for _, line := range []struct{ name, bin string }{{"1.x", v1}, {"2.x", v2}} {
		t.Run(line.name, func(t *testing.T) {
			if line.bin == "" {
				t.Skip("no binary for this line")
			}
			upstream := &upstreamCatalog{}
			upstream.models.Store([]string{"rig/old"})
			server := httptest.NewServer(upstream)
			defer server.Close()

			values := t.TempDir()
			mustWrite(t, filepath.Join(values, "url"), server.URL)
			mustWrite(t, filepath.Join(values, "key"), "not-a-key")
			state := t.TempDir()
			sink := &parkLog{}
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			d, err := New(ctx, "test-machine",
				WithBinary(v2ResolveBin(t, line.bin)), WithStateDir(state), WithLogf(sink.logf), WithDeadline(90_000),
				WithSessionEnv([]sessionenv.Entry{
					{Name: "OPENCODE_MODELS_URL", FromFile: filepath.Join(values, "url")},
					{Name: "OPENROUTER_API_KEY", FromFile: filepath.Join(values, "key")},
				}),
				withoutStraySweep(), withStatusTTL(0, 0),
				withCatalogSchedule(2*time.Second, 2*time.Second, 100*time.Millisecond, 20*time.Second))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer func() { _ = d.Shutdown() }()

			lists := func(model string) bool {
				return slices.Contains(d.Models().IDs, "openrouter/"+model)
			}
			until := func(what string, cond func() bool) {
				t.Helper()
				for deadline := time.Now().Add(90 * time.Second); !cond(); time.Sleep(200 * time.Millisecond) {
					if time.Now().After(deadline) {
						sink.mu.Lock()
						defer sink.mu.Unlock()
						t.Fatalf("timed out waiting for %s; list %v; log %q", what, d.Models().IDs, sink.lines)
					}
				}
			}
			create := func(key, model string) fleet.Session {
				t.Helper()
				sess, err := d.Create(ctx, testReq, key, fleet.SessionSpec{
					Cwd: fleet.AbsolutePath(t.TempDir()), Model: "openrouter/" + model,
				})
				if err != nil {
					t.Fatalf("Create with %s: %v", model, err)
				}
				return sess
			}

			until("the start-up refresh", func() bool { return lists("rig/old") })
			first := create("k1", "rig/old")
			before, _ := d.wasSeen(first.ID)

			upstream.models.Store([]string{"rig/old", "rig/new"})
			until("a later refresh to list the new model", func() bool { return lists("rig/new") })
			if after, _ := d.wasSeen(first.ID); after.srv != before.srv || d.phaseOf(after.srv) != phaseRunning {
				t.Error("the first session's server was replaced or stopped")
			}

			upstream.down.Store(true)
			until("a failed refresh to be recorded", func() bool {
				age, err := ReadCatalogAge(state)
				return err == nil && age != nil && !age.FailedAt.IsZero()
			})
			if !lists("rig/new") || !lists("rig/old") {
				t.Errorf("the list after a failed refresh: %v", d.Models().IDs)
			}
			// 1.x fixes its list from the file it starts with, so the new model is
			// accepted only because that file was copied in: the upstream is down.
			if line.name == "1.x" {
				create("k2", "rig/new")
				if !lists("rig/new") {
					t.Errorf("the list after that create: %v", d.Models().IDs)
				}
			}
		})
	}
}
