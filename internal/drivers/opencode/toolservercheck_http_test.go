package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// mustard #1040: the opencode check against real HTTP servers.

func TestToolServerCheck_JudgesLocalAndRemoteServers(t *testing.T) {
	clock := &checkClock{now: time.Unix(1_800_000_000, 0)}
	var hits atomic.Int32
	var sawAuth atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "" {
			sawAuth.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	exe := checkProgram(t)
	missing := filepath.Join(t.TempDir(), "absent")
	servers := checkServers(t, map[string]any{
		"cards":   localServerDef(exe, map[string]any{"agents": []string{"reviewer"}}, nil),
		"issues":  remoteServerDef(srv.URL+"/mcp", map[string]any{"agents": []string{"reviewer"}}, map[string]string{"Authorization": "Bearer {env:ISSUES_TOKEN}"}),
		"missing": localServerDef(missing, nil, nil),
		"other":   localServerDef(exe, map[string]any{"agents": []string{"someone-else"}}, nil),
	})
	entries := []sessionenv.Entry{{Name: "ISSUES_TOKEN", FromFile: checkValueFile(t, "secret")}}
	d := newCheckDriver(t, clock, servers, WithSessionEnv(entries))

	got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", "cards", "issues", "wiki", "other", "missing")})
	if len(got) != 1 || got[0].Refused {
		t.Fatalf("result = %+v", got)
	}
	rows := got[0].Rows
	if len(rows) != 5 {
		t.Fatalf("rows = %d, want 5: %+v", len(rows), rows)
	}
	byName := map[string]fleet.ToolServerRow{}
	for _, row := range rows {
		byName[row.Name] = row
	}
	want := map[string]fleet.ToolServerRow{
		"cards": {Name: "cards", Available: fleet.ToolServerJudgement{State: fleet.ToolServerStateYes},
			Reachable: fleet.ToolServerJudgement{State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceProgramFound, CheckedAt: &clock.now}},
		"issues": {Name: "issues", Available: fleet.ToolServerJudgement{State: fleet.ToolServerStateYes},
			Reachable: fleet.ToolServerJudgement{State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceAnswered, CheckedAt: &clock.now}},
		"missing": {Name: "missing", Available: fleet.ToolServerJudgement{State: fleet.ToolServerStateYes},
			Reachable: fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerProgramMissing, CheckedAt: &clock.now}},
		"other": {Name: "other", Available: fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerOutsideSelector},
			Reachable: fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerNotAvailable}},
		"wiki": {Name: "wiki", Available: fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerNotConfigured},
			Reachable: fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerNotAvailable}},
	}
	for i, row := range rows {
		wantRow, ok := want[row.Name]
		if !ok {
			t.Fatalf("unexpected row %d: %+v", i, row)
		}
		if row.Name != wantRow.Name {
			t.Errorf("row %d name = %q, want %q", i, row.Name, wantRow.Name)
		}
		if row.Available.State != wantRow.Available.State || row.Available.Reason != wantRow.Available.Reason || row.Available.Evidence != wantRow.Available.Evidence {
			t.Errorf("%s available = %+v, want %+v", row.Name, row.Available, wantRow.Available)
		}
		if row.Reachable.State != wantRow.Reachable.State || row.Reachable.Reason != wantRow.Reachable.Reason || row.Reachable.Evidence != wantRow.Reachable.Evidence {
			t.Errorf("%s reachable = %+v, want %+v", row.Name, row.Reachable, wantRow.Reachable)
		}
		if (row.Reachable.CheckedAt == nil) != (wantRow.Reachable.CheckedAt == nil) {
			t.Errorf("%s reachable checkedAt = %v, want presence %v", row.Name, row.Reachable.CheckedAt, wantRow.Reachable.CheckedAt != nil)
		}
		if row.Reachable.CheckedAt != nil && !row.Reachable.CheckedAt.Equal(clock.Now()) {
			t.Errorf("%s reachable checkedAt = %v, want %v", row.Name, row.Reachable.CheckedAt, clock.Now())
		}
	}
	if hits.Load() != 1 {
		t.Errorf("remote server hits = %d, want 1", hits.Load())
	}
	if sawAuth.Load() {
		t.Error("the remote server received an Authorization header")
	}
	if rows[0].Name != "cards" || rows[1].Name != "issues" || rows[3].Name != "other" || rows[4].Name != "missing" {
		t.Errorf("rows are not in request order: %v", rowNames(rows))
	}
}

func rowNames(rows []fleet.ToolServerRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Name
	}
	return out
}

func TestToolServerCheck_CredentialSupply(t *testing.T) {
	exe := checkProgram(t)
	templatedDir := t.TempDir()
	templated := filepath.Join(templatedDir, "{agent}-key")
	if err := os.WriteFile(sessionenv.ResolveFromFile(templated, "reviewer"), []byte("usable"), 0o600); err != nil {
		t.Fatal(err)
	}
	usable := func(name string) sessionenv.Entry {
		return sessionenv.Entry{Name: name, FromFile: checkValueFile(t, "usable")}
	}
	empty := func(name string) sessionenv.Entry {
		return sessionenv.Entry{Name: name, FromFile: checkValueFile(t, "")}
	}
	type judgement struct {
		state    fleet.ToolServerState
		reason   fleet.ToolServerReason
		evidence fleet.ToolServerEvidence
	}
	cases := []struct {
		name       string
		entries    func() []sessionenv.Entry
		linked     map[string]string
		spec       func() fleet.SessionSpec
		wantCards  judgement
		wantIssues judgement
		wantHits   int32
	}{
		{
			name: "supplied", entries: func() []sessionenv.Entry {
				return []sessionenv.Entry{usable("CARDS_KEY"), usable("ISSUES_TOKEN")}
			},
			wantCards:  judgement{state: fleet.ToolServerStateYes, evidence: fleet.ToolServerEvidenceProgramFound},
			wantIssues: judgement{state: fleet.ToolServerStateYes, evidence: fleet.ToolServerEvidenceAnswered}, wantHits: 1,
		},
		{
			name:       "missing",
			wantCards:  judgement{state: fleet.ToolServerStateNo, reason: fleet.ReasonToolServerCredentialMissing},
			wantIssues: judgement{state: fleet.ToolServerStateNo, reason: fleet.ReasonToolServerCredentialMissing}, wantHits: 0,
		},
		{
			name: "unusable file", entries: func() []sessionenv.Entry {
				return []sessionenv.Entry{empty("CARDS_KEY"), empty("ISSUES_TOKEN")}
			},
			wantCards:  judgement{state: fleet.ToolServerStateNo, reason: fleet.ReasonToolServerCredentialMissing},
			wantIssues: judgement{state: fleet.ToolServerStateNo, reason: fleet.ReasonToolServerCredentialMissing}, wantHits: 0,
		},
		{
			name: "templated file for the agent", entries: func() []sessionenv.Entry {
				return []sessionenv.Entry{
					{Name: "CARDS_KEY", FromFile: templated},
					{Name: "ISSUES_TOKEN", FromFile: templated},
				}
			},
			wantCards:  judgement{state: fleet.ToolServerStateYes, evidence: fleet.ToolServerEvidenceProgramFound},
			wantIssues: judgement{state: fleet.ToolServerStateYes, evidence: fleet.ToolServerEvidenceAnswered}, wantHits: 1,
		},
		{
			name:       "client-linked",
			linked:     map[string]string{"CARDS_KEY": "v", "ISSUES_TOKEN": "v"},
			wantCards:  judgement{state: fleet.ToolServerStateYes, evidence: fleet.ToolServerEvidenceProgramFound},
			wantIssues: judgement{state: fleet.ToolServerStateYes, evidence: fleet.ToolServerEvidenceAnswered}, wantHits: 1,
		},
		{
			name: "exceptUnder", entries: func() []sessionenv.Entry {
				card := usable("CARDS_KEY")
				card.AppliesTo = sessionenv.Scope{ExceptUnder: []string{portablePath("/workspace")}}
				return []sessionenv.Entry{card, usable("ISSUES_TOKEN")}
			},
			wantCards:  judgement{state: fleet.ToolServerStateNotKnown, reason: fleet.ReasonToolServerCredentialDependsOnFolder},
			wantIssues: judgement{state: fleet.ToolServerStateYes, evidence: fleet.ToolServerEvidenceAnswered}, wantHits: 1,
		},
		{
			name: "marker scoped present", entries: func() []sessionenv.Entry {
				card := usable("CARDS_KEY")
				card.AppliesTo = sessionenv.Scope{Markers: []string{"blue"}}
				return []sessionenv.Entry{card, usable("ISSUES_TOKEN")}
			},
			spec:       func() fleet.SessionSpec { return reviewerSpec("blue", "cards", "issues") },
			wantCards:  judgement{state: fleet.ToolServerStateYes, evidence: fleet.ToolServerEvidenceProgramFound},
			wantIssues: judgement{state: fleet.ToolServerStateYes, evidence: fleet.ToolServerEvidenceAnswered}, wantHits: 1,
		},
		{
			name: "marker scoped absent", entries: func() []sessionenv.Entry {
				card := usable("CARDS_KEY")
				card.AppliesTo = sessionenv.Scope{Markers: []string{"blue"}}
				return []sessionenv.Entry{card, usable("ISSUES_TOKEN")}
			},
			wantCards:  judgement{state: fleet.ToolServerStateNo, reason: fleet.ReasonToolServerCredentialMissing},
			wantIssues: judgement{state: fleet.ToolServerStateYes, evidence: fleet.ToolServerEvidenceAnswered}, wantHits: 1,
		},
		{
			name: "another runtime", entries: func() []sessionenv.Entry {
				card := usable("CARDS_KEY")
				card.AppliesTo = sessionenv.Scope{Runtimes: []string{"codex"}}
				return []sessionenv.Entry{card, usable("ISSUES_TOKEN")}
			},
			wantCards:  judgement{state: fleet.ToolServerStateNo, reason: fleet.ReasonToolServerCredentialMissing},
			wantIssues: judgement{state: fleet.ToolServerStateYes, evidence: fleet.ToolServerEvidenceAnswered}, wantHits: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			servers := checkServers(t, map[string]any{
				"cards":  localServerDef(exe, nil, map[string]string{"CARDS_KEY": "{env:CARDS_KEY}"}),
				"issues": remoteServerDef(srv.URL+"/mcp", nil, map[string]string{"Authorization": "Bearer {env:ISSUES_TOKEN}"}),
			})
			opts := []func(*Driver){}
			if tc.entries != nil {
				opts = append(opts, WithSessionEnv(tc.entries()))
			}
			if tc.linked != nil {
				link := sessionenv.NewLinked(t.TempDir())
				for name, value := range tc.linked {
					if err := link.Put(DefaultRuntime, name, []byte(value)); err != nil {
						t.Fatal(err)
					}
				}
				opts = append(opts, WithLinkedEnv(link))
			}
			d := newCheckDriver(t, nil, servers, opts...)
			spec := reviewerSpec("", "cards", "issues")
			if tc.spec != nil {
				spec = tc.spec()
			}
			got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{spec})
			if len(got) != 1 || got[0].Refused || len(got[0].Rows) != 2 {
				t.Fatalf("result = %+v", got)
			}
			check := func(name string, row fleet.ToolServerRow, want judgement) {
				t.Helper()
				got := judgement{state: row.Reachable.State, reason: row.Reachable.Reason, evidence: row.Reachable.Evidence}
				if got != want {
					t.Errorf("%s reachable = %+v, want %+v", name, got, want)
				}
				if row.Reachable.State == fleet.ToolServerStateYes && row.Reachable.CheckedAt == nil {
					t.Errorf("%s yes without checkedAt", name)
				}
				if row.Reachable.State != fleet.ToolServerStateYes && row.Reachable.Reason == "" {
					t.Errorf("%s non-yes without reason", name)
				}
			}
			check("cards", got[0].Rows[0], tc.wantCards)
			check("issues", got[0].Rows[1], tc.wantIssues)
			if hits.Load() != tc.wantHits {
				t.Errorf("remote server hits = %d, want %d", hits.Load(), tc.wantHits)
			}
		})
	}
}

func TestToolServerCheck_ClosedNetworkAndProxy(t *testing.T) {
	exe := checkProgram(t)
	clock := &checkClock{now: time.Unix(1_800_000_000, 0)}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	servers := checkServers(t, map[string]any{
		"cards":  localServerDef(exe, nil, nil),
		"issues": remoteServerDef(srv.URL+"/mcp", nil, map[string]string{"Authorization": "Bearer {env:ISSUES_TOKEN}"}),
	})
	baseToken := sessionenv.Entry{Name: "ISSUES_TOKEN", FromFile: checkValueFile(t, "usable")}
	proxyEntry := func(scope sessionenv.Scope, file string) sessionenv.Entry {
		return sessionenv.Entry{Name: "HTTPS_PROXY", FromFile: file, AppliesTo: scope}
	}

	t.Run("closed network in the request", func(t *testing.T) {
		hits.Store(0)
		d := newCheckDriver(t, clock, servers, WithSessionEnv([]sessionenv.Entry{baseToken}))
		declareSandbox(d, true)
		spec := reviewerSpec("", "cards", "issues")
		spec.Sandbox = &fleet.SandboxSpec{Network: fleet.SandboxNetworkClosed}
		got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{spec})
		if len(got) != 1 || got[0].Refused {
			t.Fatalf("result = %+v", got)
		}
		issues := got[0].Rows[1].Reachable
		if issues.State != fleet.ToolServerStateNo || issues.Reason != fleet.ReasonToolServerNetworkClosed || issues.CheckedAt == nil {
			t.Errorf("issues reachable = %+v, want no/network-closed with a time", issues)
		}
		cards := got[0].Rows[0].Reachable
		if cards.State != fleet.ToolServerStateYes || cards.Evidence != fleet.ToolServerEvidenceProgramFound {
			t.Errorf("local cards reachable = %+v, want program-found", cards)
		}
		if hits.Load() != 0 {
			t.Errorf("closed network still made %d requests", hits.Load())
		}
	})

	t.Run("proxy supplied by sessionEnv", func(t *testing.T) {
		hits.Store(0)
		entries := []sessionenv.Entry{baseToken, proxyEntry(sessionenv.Scope{}, checkValueFile(t, "http://proxy"))}
		d := newCheckDriver(t, clock, servers, WithSessionEnv(entries))
		got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", "cards", "issues")})
		if len(got) != 1 || got[0].Refused {
			t.Fatalf("result = %+v", got)
		}
		issues := got[0].Rows[1].Reachable
		if issues.State != fleet.ToolServerStateNotKnown || issues.Reason != fleet.ReasonToolServerCheckNotMade || issues.CheckedAt == nil {
			t.Errorf("issues reachable = %+v, want not-known/check-not-made with a time", issues)
		}
		if cards := got[0].Rows[0].Reachable; cards.State != fleet.ToolServerStateYes || cards.Evidence != fleet.ToolServerEvidenceProgramFound {
			t.Errorf("local cards reachable = %+v, want program-found", cards)
		}
		if hits.Load() != 0 {
			t.Errorf("a proxy still made %d requests", hits.Load())
		}
	})

	t.Run("folder-scoped proxy", func(t *testing.T) {
		hits.Store(0)
		scope := sessionenv.Scope{ExceptUnder: []string{portablePath("/workspace")}}
		entries := []sessionenv.Entry{baseToken, proxyEntry(scope, checkValueFile(t, "http://proxy"))}
		d := newCheckDriver(t, clock, servers, WithSessionEnv(entries))
		got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", "cards", "issues")})
		issues := got[0].Rows[1].Reachable
		if issues.State != fleet.ToolServerStateNotKnown || issues.Reason != fleet.ReasonToolServerCheckNotMade {
			t.Errorf("issues reachable = %+v, want not-known/check-not-made", issues)
		}
		if hits.Load() != 0 {
			t.Errorf("a folder-scoped proxy still made %d requests", hits.Load())
		}
	})

	t.Run("proxy outside the selector", func(t *testing.T) {
		hits.Store(0)
		scope := sessionenv.Scope{Agents: []string{"someone-else"}}
		entries := []sessionenv.Entry{baseToken, proxyEntry(scope, checkValueFile(t, "http://proxy"))}
		d := newCheckDriver(t, clock, servers, WithSessionEnv(entries))
		got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", "cards", "issues")})
		issues := got[0].Rows[1].Reachable
		if issues.State != fleet.ToolServerStateYes || issues.Evidence != fleet.ToolServerEvidenceAnswered {
			t.Errorf("issues reachable = %+v, want yes/answered", issues)
		}
		if hits.Load() != 1 {
			t.Errorf("hits = %d, want 1", hits.Load())
		}
	})

	t.Run("absent proxy file", func(t *testing.T) {
		hits.Store(0)
		entries := []sessionenv.Entry{baseToken, proxyEntry(sessionenv.Scope{}, filepath.Join(t.TempDir(), "absent"))}
		d := newCheckDriver(t, clock, servers, WithSessionEnv(entries))
		got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", "cards", "issues")})
		issues := got[0].Rows[1].Reachable
		if issues.State != fleet.ToolServerStateYes || issues.Evidence != fleet.ToolServerEvidenceAnswered {
			t.Errorf("issues reachable = %+v, want yes/answered", issues)
		}
		if hits.Load() != 1 {
			t.Errorf("hits = %d, want 1", hits.Load())
		}
	})
}

func TestToolServerCheck_LateIsNotFailed(t *testing.T) {
	clock := &checkClock{now: time.Unix(1_800_000_000, 0)}
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			close(started)
			<-release
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	d := newCheckDriver(t, clock, checkServers(t, map[string]any{
		"issues": remoteServerDef(srv.URL+"/mcp", nil, nil),
	}))

	ctx, cancel := context.WithCancel(context.Background())
	results := make(chan []driver.ToolServerCheckResult, 1)
	go func() {
		results <- d.CheckToolServers(ctx, []fleet.SessionSpec{reviewerSpec("", "issues")})
	}()
	<-started
	cancel()
	got := <-results
	if len(got) != 1 || got[0].Refused || len(got[0].Rows) != 1 {
		t.Fatalf("result = %+v", got)
	}
	late := got[0].Rows[0].Reachable
	if late.State != fleet.ToolServerStateNotKnown || late.Reason != fleet.ReasonToolServerTimedOut {
		t.Fatalf("expired wait read %+v, want not-known/timed-out", late)
	}
	if late.CheckedAt == nil || !late.CheckedAt.Equal(clock.Now()) {
		t.Fatalf("timed-out row checkedAt = %v, want %v", late.CheckedAt, clock.Now())
	}

	// The late result is still cached for the next ask.
	close(release)
	waitCheckDone(t, d, "issues")
	next := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", "issues")})
	if len(next) != 1 || len(next[0].Rows) != 1 {
		t.Fatalf("next result = %+v", next)
	}
	served := next[0].Rows[0].Reachable
	if served.State != fleet.ToolServerStateYes || served.Evidence != fleet.ToolServerEvidenceAnswered {
		t.Fatalf("next ask = %+v, want the late yes/answered", served)
	}
	if served.CheckedAt == nil || !served.CheckedAt.Equal(clock.Now()) {
		t.Errorf("cached checkedAt = %v, want the probe's time %v", served.CheckedAt, clock.Now())
	}
	mu.Lock()
	if calls != 1 {
		t.Errorf("next ask made a second request (calls=%d)", calls)
	}
	mu.Unlock()

	// An expired result is never served.
	clock.Advance(toolCheckTTL)
	expired := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", "issues")})
	if len(expired) != 1 || len(expired[0].Rows) != 1 || expired[0].Rows[0].Reachable.State != fleet.ToolServerStateYes {
		t.Fatalf("ask past TTL = %+v, want a fresh yes", expired)
	}
	mu.Lock()
	if calls != 2 {
		t.Errorf("past TTL: calls = %d, want 2 (the expired answer was served)", calls)
	}
	mu.Unlock()
}

func TestToolServerCheck_BoundsOutboundRequests(t *testing.T) {
	t.Run("one request per server across callers and markers", func(t *testing.T) {
		var mu sync.Mutex
		hits := map[string]int{}
		var active, maxActive int
		started := make(chan string, 8)
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[r.URL.Path]++
			active++
			if active > maxActive {
				maxActive = active
			}
			mu.Unlock()
			started <- r.URL.Path
			<-release
			mu.Lock()
			active--
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
			srv.Close()
		})
		names := []string{"s0", "s1", "s2", "s3"}
		defs := map[string]any{}
		for _, name := range names {
			defs[name] = remoteServerDef(srv.URL+"/"+name, nil, nil)
		}
		d := newCheckDriver(t, &checkClock{now: time.Unix(1_800_000_000, 0)}, checkServers(t, defs))
		sessions := []fleet.SessionSpec{
			reviewerSpec("", names...),
			reviewerSpec("m1", names...),
			reviewerSpec("m2", names...),
			reviewerSpec("m3", names...),
			reviewerSpec("m4", names...),
			reviewerSpec("m5", names...),
		}
		results := make(chan []driver.ToolServerCheckResult, 100)
		for i := 0; i < 100; i++ {
			go func() {
				results <- d.CheckToolServers(context.Background(), sessions)
			}()
		}
		for i := 0; i < len(names); i++ {
			<-started
		}
		mu.Lock()
		if len(hits) != len(names) {
			t.Errorf("servers contacted while blocked = %d, want %d", len(hits), len(names))
		}
		for _, name := range names {
			if hits["/"+name] != 1 {
				t.Errorf("%s hits = %d, want 1", name, hits["/"+name])
			}
		}
		if maxActive > toolCheckSlots {
			t.Errorf("active requests = %d, want at most %d", maxActive, toolCheckSlots)
		}
		mu.Unlock()
		close(release)
		for i := 0; i < 100; i++ {
			got := <-results
			if len(got) != len(sessions) {
				t.Fatalf("results = %d, want %d", len(got), len(sessions))
			}
			for si, res := range got {
				if res.Refused || len(res.Rows) != len(names) {
					t.Fatalf("session %d = %+v", si, res)
				}
				for _, row := range res.Rows {
					if row.Reachable.State != fleet.ToolServerStateYes || row.Reachable.Evidence != fleet.ToolServerEvidenceAnswered {
						t.Fatalf("row %s = %+v, want yes/answered", row.Name, row.Reachable)
					}
				}
			}
		}
		mu.Lock()
		for _, name := range names {
			if hits["/"+name] != 1 {
				t.Errorf("after all callers, %s hits = %d, want 1", name, hits["/"+name])
			}
		}
		if maxActive > toolCheckSlots {
			t.Errorf("max active = %d, want at most %d", maxActive, toolCheckSlots)
		}
		mu.Unlock()
	})

	t.Run("at most four checks at once", func(t *testing.T) {
		var mu sync.Mutex
		hits := map[string]int{}
		var active, maxActive int
		started := make(chan string, 16)
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[r.URL.Path]++
			active++
			if active > maxActive {
				maxActive = active
			}
			mu.Unlock()
			started <- r.URL.Path
			<-release
			mu.Lock()
			active--
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
			srv.Close()
		})
		names := []string{"t0", "t1", "t2", "t3", "t4", "t5"}
		defs := map[string]any{}
		for _, name := range names {
			defs[name] = remoteServerDef(srv.URL+"/"+name, nil, nil)
		}
		d := newCheckDriver(t, &checkClock{now: time.Unix(1_800_000_000, 0)}, checkServers(t, defs))
		first := make(chan []driver.ToolServerCheckResult, 1)
		go func() {
			first <- d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", names...)})
		}()
		for i := 0; i < toolCheckSlots; i++ {
			<-started
		}
		mu.Lock()
		if countHits(hits) != toolCheckSlots {
			t.Errorf("requests started while kept blocked = %d, want %d", countHits(hits), toolCheckSlots)
		}
		if maxActive > toolCheckSlots {
			t.Errorf("active = %d, want at most %d", maxActive, toolCheckSlots)
		}
		mu.Unlock()
		close(release)
		got := <-first
		if len(got) != 1 || got[0].Refused || len(got[0].Rows) != len(names) {
			t.Fatalf("first result = %+v", got)
		}
		// The remaining servers are checked by the next ask; no server is ever
		// contacted more than once.
		second := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", names...)})
		if len(second) != 1 || len(second[0].Rows) != len(names) {
			t.Fatalf("second result = %+v", second)
		}
		for _, res := range [][]fleet.ToolServerRow{got[0].Rows, second[0].Rows} {
			for _, row := range res {
				if row.Reachable.State == fleet.ToolServerStateYes {
					if row.Reachable.Evidence != fleet.ToolServerEvidenceAnswered {
						t.Errorf("%s yes evidence = %q", row.Name, row.Reachable.Evidence)
					}
				} else if row.Reachable.Reason != fleet.ReasonToolServerCheckNotMade {
					t.Errorf("%s reachable = %+v, want yes or check-not-made", row.Name, row.Reachable)
				}
			}
		}
		mu.Lock()
		for _, name := range names {
			if hits["/"+name] != 1 {
				t.Errorf("%s hits = %d, want 1", name, hits["/"+name])
			}
		}
		if maxActive > toolCheckSlots {
			t.Errorf("max active = %d, want at most %d", maxActive, toolCheckSlots)
		}
		mu.Unlock()
	})

	t.Run("no slot reads check-not-made", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)
		clock := &checkClock{now: time.Unix(1_800_000_000, 0)}
		d := newCheckDriver(t, clock, checkServers(t, map[string]any{
			"solo": remoteServerDef(srv.URL+"/mcp", nil, nil),
		}))
		d.toolChecks.slots = make(chan struct{}, toolCheckSlots)
		for i := 0; i < toolCheckSlots; i++ {
			d.toolChecks.slots <- struct{}{}
		}
		got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", "solo")})
		if len(got) != 1 || len(got[0].Rows) != 1 {
			t.Fatalf("result = %+v", got)
		}
		row := got[0].Rows[0].Reachable
		if row.State != fleet.ToolServerStateNotKnown || row.Reason != fleet.ReasonToolServerCheckNotMade || row.CheckedAt == nil {
			t.Fatalf("no-slot row = %+v, want not-known/check-not-made with a time", row)
		}
		if hits.Load() != 0 {
			t.Errorf("a request was made with every slot taken: hits=%d", hits.Load())
		}
	})
}

func countHits(hits map[string]int) int {
	total := 0
	for _, n := range hits {
		total += n
	}
	return total
}

func TestToolServerCheck_ProbeHTTPBehaviours(t *testing.T) {
	clock := &checkClock{now: time.Unix(1_800_000_000, 0)}
	d := newCheckDriver(t, clock, checkServers(t, map[string]any{}))

	t.Run("redirect is not followed", func(t *testing.T) {
		var targetHits atomic.Int32
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/target" {
				targetHits.Add(1)
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Redirect(w, r, srv.URL+"/target?mark=SECRET", http.StatusFound)
		}))
		t.Cleanup(srv.Close)
		got := d.probeRemoteServer(context.Background(), toolServer{name: "r", url: srv.URL + "/start"})
		if got.State != fleet.ToolServerStateNotKnown || got.Reason != fleet.ReasonToolServerUnclearAnswer {
			t.Fatalf("redirect = %+v, want not-known/unclear-answer", got)
		}
		if targetHits.Load() != 0 {
			t.Errorf("the redirect target got %d requests", targetHits.Load())
		}
		if strings.Contains(string(got.Reason), "SECRET") || strings.Contains(string(got.Reason), srv.URL) {
			t.Errorf("the answer carries the location: %+v", got)
		}
	})

	t.Run("malformed HTTP", func(t *testing.T) {
		url := rawHTTPServer(t, "NOT HTTP\r\n\r\n")
		got := d.probeRemoteServer(context.Background(), toolServer{name: "bad", url: url})
		if got.State != fleet.ToolServerStateNotKnown || got.Reason != fleet.ReasonToolServerUnclearAnswer {
			t.Fatalf("malformed = %+v, want not-known/unclear-answer", got)
		}
	})

	t.Run("extra bytes after the response", func(t *testing.T) {
		url := rawHTTPServer(t, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\nEXTRA")
		got := d.probeRemoteServer(context.Background(), toolServer{name: "extra", url: url})
		if got.State != fleet.ToolServerStateYes || got.Evidence != fleet.ToolServerEvidenceAnswered {
			t.Fatalf("extra bytes = %+v, want yes/answered", got)
		}
	})

	t.Run("TLS failure", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)
		got := d.probeRemoteServer(context.Background(), toolServer{name: "tls", url: srv.URL + "/mcp"})
		if got.State != fleet.ToolServerStateNotKnown || got.Reason != fleet.ReasonToolServerUnclearAnswer {
			t.Fatalf("TLS failure = %+v, want not-known/unclear-answer", got)
		}
	})

	t.Run("refused", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		if err := ln.Close(); err != nil {
			t.Fatal(err)
		}
		got := d.probeRemoteServer(context.Background(), toolServer{name: "closed", url: "http://" + addr + "/mcp"})
		if got.State != fleet.ToolServerStateNo || got.Reason != fleet.ReasonToolServerCannotConnect {
			t.Fatalf("closed port = %+v, want no/cannot-connect", got)
		}
	})
}

func rawHTTPServer(t *testing.T, reply string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 4096)
		_, _ = conn.Read(buf)
		_, _ = conn.Write([]byte(reply))
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return "http://" + ln.Addr().String() + "/mcp"
}

func TestToolServerCheck_ProbeSendsNoCredential(t *testing.T) {
	var mu sync.Mutex
	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotHeaders = r.Header.Clone()
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	const secret = "SECRET-value-behind-the-reference"
	entries := []sessionenv.Entry{{Name: "ISSUES_TOKEN", FromFile: checkValueFile(t, secret)}}
	d := newCheckDriver(t, nil, checkServers(t, map[string]any{
		"issues": remoteServerDef(srv.URL+"/mcp", nil, map[string]string{
			"Authorization": "Bearer {env:ISSUES_TOKEN}",
			"X-Key":         "{env:ISSUES_TOKEN}",
		}),
	}), WithSessionEnv(entries))
	got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", "issues")})
	if len(got) != 1 || len(got[0].Rows) != 1 || got[0].Rows[0].Reachable.State != fleet.ToolServerStateYes {
		t.Fatalf("result = %+v", got)
	}
	mu.Lock()
	headers := gotHeaders
	mu.Unlock()
	if headers.Get("Authorization") != "" {
		t.Error("the check sent an Authorization header")
	}
	if headers.Get("X-Key") != "" {
		t.Error("the check sent a configured header")
	}
	if accept := headers.Get("Accept"); !strings.Contains(accept, "application/json") {
		t.Errorf("Accept = %q, want application/json", accept)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), srv.URL) {
		t.Errorf("an answer carries a secret or the address: %s", raw)
	}
}

func TestToolServerCheck_ShutdownEndsChecks(t *testing.T) {
	started := make(chan struct{})
	handlerDone := make(chan struct{})
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
		}
		<-r.Context().Done()
		close(handlerDone)
	}))
	t.Cleanup(srv.Close)
	d := newCheckDriver(t, nil, checkServers(t, map[string]any{
		"issues": remoteServerDef(srv.URL+"/mcp", nil, nil),
	}))
	results := make(chan []driver.ToolServerCheckResult, 1)
	go func() {
		results <- d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", "issues")})
	}()
	<-started
	if err := d.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	<-handlerDone
	got := <-results
	if len(got) != 1 || len(got[0].Rows) != 1 {
		t.Fatalf("result = %+v", got)
	}
	if got[0].Rows[0].Reachable.State == fleet.ToolServerStateYes {
		t.Errorf("a check ended by shutdown read yes: %+v", got[0].Rows[0])
	}
	// No check starts after shutdown.
	after := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", "issues")})
	if len(after) != 1 || len(after[0].Rows) != 1 || after[0].Rows[0].Reachable.Reason != fleet.ReasonToolServerCheckNotMade {
		t.Fatalf("after shutdown = %+v, want check-not-made", after)
	}
	if hits.Load() != 1 {
		t.Errorf("hits after shutdown call = %d, want 1", hits.Load())
	}
}

// muster #1040 oracle: four servers, the right state for each, on the machine
// itself behind the real mux and through a peer.
func fourServerCheckWorld(t *testing.T) (*Driver, *checkClock, []string, map[string]fleet.ToolServerJudgement) {
	t.Helper()
	clock := &checkClock{now: time.Unix(1_800_000_000, 0)}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(up.Close)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	downAddr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	exe := checkProgram(t)
	servers := checkServers(t, map[string]any{
		"cards":  localServerDef(exe, map[string]any{"agents": []string{"pilot"}}, nil),
		"issues": remoteServerDef(up.URL+"/mcp", map[string]any{"agents": []string{"pilot"}}, nil),
		"down":   remoteServerDef("http://"+downAddr+"/mcp", map[string]any{"agents": []string{"pilot"}}, nil),
	})
	d := newCheckDriver(t, clock, servers)
	d.baseURL = "http://127.0.0.1:1"
	d.deadline = 2 * time.Second
	names := []string{"cards", "issues", "down", "wiki"}
	want := map[string]fleet.ToolServerJudgement{
		"cards":  {State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceProgramFound, CheckedAt: &clock.now},
		"issues": {State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceAnswered, CheckedAt: &clock.now},
		"down":   {State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerCannotConnect, CheckedAt: &clock.now},
		"wiki":   {State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerNotAvailable},
	}
	return d, clock, names, want
}

func assertFourServerAnswer(t *testing.T, raw []byte, machine string, names []string, want map[string]fleet.ToolServerJudgement) {
	t.Helper()
	var got fleet.ToolServerCheck
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("answer %s: %v", raw, err)
	}
	if got.Machine != fleet.MachineId(machine) || got.Runtime != DefaultRuntime {
		t.Fatalf("answer machine/runtime = %s/%s, want %s/opencode", got.Machine, got.Runtime, machine)
	}
	if got.CheckedAt == nil {
		t.Errorf("top-level checkedAt is absent")
	}
	if len(got.Servers) != len(names) {
		t.Fatalf("rows = %d, want %d: %+v", len(got.Servers), len(names), got.Servers)
	}
	for i, row := range got.Servers {
		if row.Name != names[i] {
			t.Errorf("row %d name = %q, want %q", i, row.Name, names[i])
		}
		wantReach := want[row.Name]
		if row.Available.State != fleet.ToolServerStateYes && row.Name != "wiki" {
			t.Errorf("%s available = %+v, want yes", row.Name, row.Available)
		}
		if row.Name == "wiki" {
			if row.Available.State != fleet.ToolServerStateNo || row.Available.Reason != fleet.ReasonToolServerNotConfigured {
				t.Errorf("wiki available = %+v, want no/not-configured", row.Available)
			}
		}
		if row.Reachable.State != wantReach.State || row.Reachable.Reason != wantReach.Reason || row.Reachable.Evidence != wantReach.Evidence {
			t.Errorf("%s reachable = %+v, want %+v", row.Name, row.Reachable, wantReach)
		}
		if (row.Reachable.CheckedAt == nil) != (wantReach.CheckedAt == nil) {
			t.Errorf("%s reachable checkedAt = %v, want presence %v", row.Name, row.Reachable.CheckedAt, wantReach.CheckedAt != nil)
		}
	}
}

func opencodeCheckPost(t *testing.T, srv *httptest.Server, machine, runtime string, names []string) (int, []byte) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"agentSpec": map[string]any{"name": "pilot", "mcpServers": names},
	})
	req, err := http.NewRequest(http.MethodPost,
		srv.URL+"/v1/machines/"+machine+"/runtimes/"+runtime+"/tool-servers/check", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer t")
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func TestToolServerCheck_FourServersOnThisMachine(t *testing.T) {
	d, _, names, want := fourServerCheckWorld(t)
	svc := service.New("testbox")
	if err := svc.RegisterLocalDriver(DefaultRuntime, d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: "t"}))
	t.Cleanup(srv.Close)

	code, raw := opencodeCheckPost(t, srv, "testbox", string(DefaultRuntime), names)
	if code != http.StatusOK {
		t.Fatalf("status = %d %s", code, raw)
	}
	assertFourServerAnswer(t, raw, "testbox", names, want)
}

func TestToolServerCheck_FourServersThroughAPeer(t *testing.T) {
	d, _, names, want := fourServerCheckWorld(t)
	peer := service.New("peerbox")
	if err := peer.RegisterLocalDriver(DefaultRuntime, d); err != nil {
		t.Fatal(err)
	}
	peerSrv := httptest.NewServer(service.NewMux(peer, service.Config{Token: "t", AllowPeerRelay: true}))
	t.Cleanup(peerSrv.Close)
	home := service.New("homebox")
	if err := home.RegisterPeerDriver("peerbox", remote.New("peerbox", peerSrv.URL,
		remote.WithSelf("homebox"), remote.WithIdentity("t"))); err != nil {
		t.Fatal(err)
	}
	homeSrv := httptest.NewServer(service.NewMux(home, service.Config{Token: "t"}))
	t.Cleanup(homeSrv.Close)

	code, raw := opencodeCheckPost(t, homeSrv, "peerbox", string(DefaultRuntime), names)
	if code != http.StatusOK {
		t.Fatalf("status = %d %s", code, raw)
	}
	assertFourServerAnswer(t, raw, "peerbox", names, want)
}

// muster #1040 oracle: the check agrees with the create, over agent, mode,
// access, posture, sandbox and operator policy, with no marker. available yes
// means the create accepts the name; no means it refuses that name for that
// cause; create-refused means it refuses the request.
func TestToolServerCheck_AgreesWithTheCreate(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	exe := checkProgram(t)
	servers := checkServers(t, map[string]any{
		"cards":  localServerDef(exe, map[string]any{"agents": []string{"pilot"}}, nil),
		"always": localServerDef(exe, map[string]any{"agents": []string{"pilot"}, "permissionModes": []string{"default", "bypass"}}, nil),
		"other":  localServerDef(exe, map[string]any{"agents": []string{"someone-else"}}, nil),
	})
	d, _ := newIsolatedDriver(t, WithOperatorToolServers(servers))
	// This host has no sandbox to enforce: a create naming one is refused, and
	// the check reports create-refused without taking a measurement.
	d.sandbox = nil
	d.sandboxWhy = ""
	const machine = "test-machine"
	svc := service.New(machine)
	if err := svc.RegisterLocalDriver(DefaultRuntime, d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: "t", AllowLocalMutations: true}))
	t.Cleanup(srv.Close)

	type wantKind int
	const (
		wantAccepted wantKind = iota
		wantNameRefused
		wantCreateRefused
		wantInvalid
	)
	type agreeCase struct {
		name           string
		edit           func(map[string]any)
		permissionMode string
		posture        map[string]any
		sandbox        map[string]any
		policy         createpolicy.Policy
		want           wantKind
		refusedReasons map[string]fleet.ToolServerReason
	}
	baseSpec := func() map[string]any {
		return map[string]any{"name": "pilot", "mcpServers": []string{"cards"}}
	}
	pilotScope := sessionenv.Scope{Agents: []string{"pilot"}}
	cases := []agreeCase{
		{name: "valid", want: wantAccepted},
		{name: "valid explicit default mode", permissionMode: "default", want: wantAccepted},
		{name: "bypass mode is outside the default server's selector", permissionMode: "bypass", want: wantNameRefused,
			refusedReasons: map[string]fleet.ToolServerReason{"cards": fleet.ReasonToolServerOutsideSelector}},
		{name: "valid bypass mode with a bypass server", permissionMode: "bypass", edit: func(s map[string]any) {
			s["mcpServers"] = []string{"always"}
		}, want: wantAccepted},
		{name: "access allow lowers to bypass and is outside the default server's selector",
			edit: func(s map[string]any) { s["access"] = "allow" }, want: wantNameRefused,
			refusedReasons: map[string]fleet.ToolServerReason{"cards": fleet.ReasonToolServerOutsideSelector}},
		{name: "valid access allow with a bypass server", edit: func(s map[string]any) {
			s["access"] = "allow"
			s["mcpServers"] = []string{"always"}
		}, want: wantAccepted},
		{name: "valid access ask", edit: func(s map[string]any) { s["access"] = "ask" }, want: wantAccepted},
		{name: "agent name selects the other server", edit: func(s map[string]any) {
			s["name"] = "someone-else"
			s["mcpServers"] = []string{"other"}
		}, want: wantAccepted},
		{name: "agent name is outside the selector", edit: func(s map[string]any) {
			s["mcpServers"] = []string{"cards", "other"}
		}, want: wantNameRefused, refusedReasons: map[string]fleet.ToolServerReason{
			"other": fleet.ReasonToolServerOutsideSelector,
		}},
		{name: "server not configured", edit: func(s map[string]any) {
			s["mcpServers"] = []string{"cards", "wiki"}
		}, want: wantNameRefused, refusedReasons: map[string]fleet.ToolServerReason{
			"wiki": fleet.ReasonToolServerNotConfigured,
		}},
		{name: "mode auto refused", permissionMode: "auto", want: wantCreateRefused},
		{name: "access sandboxed needs a sandbox", edit: func(s map[string]any) {
			s["access"] = "sandboxed"
		}, want: wantCreateRefused},
		{name: "posture confines without a sandbox", posture: map[string]any{"files": map[string]any{}}, want: wantCreateRefused},
		{name: "sandbox without confinement", sandbox: map[string]any{"network": "closed"}, want: wantCreateRefused},
		{name: "operator access rule sandboxed", policy: createpolicy.Policy{{
			AppliesTo: pilotScope, Access: fleet.AgentAccessSandboxed,
		}}, want: wantCreateRefused},
		{name: "operator access rule with body posture is invalid",
			policy:  createpolicy.Policy{{AppliesTo: pilotScope, Access: fleet.AgentAccessAllow}},
			posture: map[string]any{"files": map[string]any{}},
			want:    wantInvalid},
		{name: "operator sandbox rule required",
			policy: createpolicy.Policy{{
				AppliesTo: pilotScope,
				Sandbox: &createpolicy.SandboxRule{
					Mode: createpolicy.SandboxRequired,
					Spec: fleet.SandboxSpec{Network: fleet.SandboxNetworkClosed},
				},
			}},
			want: wantCreateRefused},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := svc.SetCreatePolicy(tc.policy); err != nil {
				t.Fatal(err)
			}
			spec := baseSpec()
			if tc.edit != nil {
				tc.edit(spec)
			}
			cwd := t.TempDir()
			createBody := map[string]any{
				"runtime":   string(DefaultRuntime),
				"cwd":       cwd,
				"agentSpec": spec,
			}
			checkBody := map[string]any{"agentSpec": spec}
			if tc.permissionMode != "" {
				createBody["permissionMode"] = tc.permissionMode
				checkBody["permissionMode"] = tc.permissionMode
			}
			if tc.posture != nil {
				createBody["posture"] = tc.posture
				checkBody["posture"] = tc.posture
			}
			if tc.sandbox != nil {
				createBody["sandbox"] = tc.sandbox
				checkBody["sandbox"] = tc.sandbox
			}

			createRaw, _ := json.Marshal(createBody)
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/machines/"+machine+"/sessions", strings.NewReader(string(createRaw)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer t")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "k1040-"+strconv.Itoa(i))
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			createStatus := resp.StatusCode
			rawCreate, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			checkRaw, _ := json.Marshal(checkBody)
			req, err = http.NewRequest(http.MethodPost,
				srv.URL+"/v1/machines/"+machine+"/runtimes/"+string(DefaultRuntime)+"/tool-servers/check",
				strings.NewReader(string(checkRaw)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer t")
			req.Header.Set("Content-Type", "application/json")
			resp, err = srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			checkStatus := resp.StatusCode
			rawCheck, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			namesAny := spec["mcpServers"].([]string)
			names := append([]string(nil), namesAny...)

			switch tc.want {
			case wantAccepted:
				if createStatus != http.StatusCreated {
					t.Fatalf("create = %d %s, want 201", createStatus, rawCreate)
				}
				if checkStatus != http.StatusOK {
					t.Fatalf("check = %d %s, want 200", checkStatus, rawCheck)
				}
				var got fleet.ToolServerCheck
				if err := json.Unmarshal(rawCheck, &got); err != nil {
					t.Fatalf("answer %s: %v", rawCheck, err)
				}
				if len(got.Servers) != len(names) {
					t.Fatalf("rows = %d, want %d: %+v", len(got.Servers), len(names), got.Servers)
				}
				for j, row := range got.Servers {
					if row.Name != names[j] {
						t.Errorf("row %d name = %q, want %q", j, row.Name, names[j])
					}
					if row.Available.State != fleet.ToolServerStateYes {
						t.Errorf("%s available = %+v, want yes", row.Name, row.Available)
					}
					if row.Reachable.State != fleet.ToolServerStateYes || row.Reachable.Evidence != fleet.ToolServerEvidenceProgramFound {
						t.Errorf("%s reachable = %+v, want yes/program-found", row.Name, row.Reachable)
					}
				}
			case wantNameRefused:
				if createStatus != http.StatusBadRequest {
					t.Fatalf("create = %d %s, want 400 naming the refused server", createStatus, rawCreate)
				}
				var env fleet.ErrorEnvelope
				if err := json.Unmarshal(rawCreate, &env); err != nil {
					t.Fatalf("create error %s: %v", rawCreate, err)
				}
				if env.Error.Kind != fleet.ErrorInvalid || !strings.Contains(env.Error.Message, "agentSpec.mcpServers") {
					t.Fatalf("create error = %s, want a name refusal", rawCreate)
				}
				for refused := range tc.refusedReasons {
					if !strings.Contains(env.Error.Message, `"`+refused+`"`) {
						t.Errorf("create message does not name %q: %s", refused, env.Error.Message)
					}
				}
				if checkStatus != http.StatusOK {
					t.Fatalf("check = %d %s, want 200", checkStatus, rawCheck)
				}
				var got fleet.ToolServerCheck
				if err := json.Unmarshal(rawCheck, &got); err != nil {
					t.Fatalf("answer %s: %v", rawCheck, err)
				}
				if len(got.Servers) != len(names) {
					t.Fatalf("rows = %d, want %d: %+v", len(got.Servers), len(names), got.Servers)
				}
				for _, row := range got.Servers {
					if reason, refused := tc.refusedReasons[row.Name]; refused {
						if row.Available.State != fleet.ToolServerStateNo || row.Available.Reason != reason {
							t.Errorf("%s available = %+v, want no/%s", row.Name, row.Available, reason)
						}
						if row.Reachable.State != fleet.ToolServerStateNotKnown || row.Reachable.Reason != fleet.ReasonToolServerNotAvailable {
							t.Errorf("%s reachable = %+v, want not-known/not-available", row.Name, row.Reachable)
						}
					} else if row.Available.State != fleet.ToolServerStateYes {
						t.Errorf("%s available = %+v, want yes", row.Name, row.Available)
					}
				}
			case wantCreateRefused:
				if createStatus >= 200 && createStatus < 300 {
					t.Fatalf("create = %d %s, want a refusal", createStatus, rawCreate)
				}
				var env fleet.ErrorEnvelope
				if err := json.Unmarshal(rawCreate, &env); err != nil {
					t.Fatalf("create error %s: %v", rawCreate, err)
				}
				if strings.Contains(env.Error.Message, "agentSpec.mcpServers") {
					t.Fatalf("create refused a server name, not the request: %s", rawCreate)
				}
				if checkStatus != http.StatusOK {
					t.Fatalf("check = %d %s, want 200", checkStatus, rawCheck)
				}
				var got fleet.ToolServerCheck
				if err := json.Unmarshal(rawCheck, &got); err != nil {
					t.Fatalf("answer %s: %v", rawCheck, err)
				}
				if len(got.Servers) != len(names) {
					t.Fatalf("rows = %d, want %d: %+v", len(got.Servers), len(names), got.Servers)
				}
				for _, row := range got.Servers {
					for field, j := range map[string]fleet.ToolServerJudgement{"available": row.Available, "reachable": row.Reachable} {
						if j.State != fleet.ToolServerStateNotKnown || j.Reason != fleet.ReasonToolServerCreateRefused {
							t.Errorf("%s %s = %+v, want not-known/create-refused", row.Name, field, j)
						}
					}
				}
			case wantInvalid:
				if createStatus != http.StatusBadRequest {
					t.Fatalf("create = %d %s, want 400", createStatus, rawCreate)
				}
				if checkStatus != http.StatusBadRequest {
					t.Fatalf("check = %d %s, want 400", checkStatus, rawCheck)
				}
				var createErr, checkErr fleet.ErrorEnvelope
				if err := json.Unmarshal(rawCreate, &createErr); err != nil {
					t.Fatalf("create error %s: %v", rawCreate, err)
				}
				if err := json.Unmarshal(rawCheck, &checkErr); err != nil {
					t.Fatalf("check error %s: %v", rawCheck, err)
				}
				if createErr.Error.Message != checkErr.Error.Message ||
					createErr.Error.Kind != checkErr.Error.Kind ||
					createErr.Error.Reason != checkErr.Error.Reason {
					t.Errorf("create error = %+v, check error = %+v; want the same", createErr.Error, checkErr.Error)
				}
			}
		})
	}
}

// muster #1040 oracle: only a marker can make these rules take effect, so each
// affected row reads depends-on-marker and the rows no marker can change keep
// yes or no.
func TestToolServerCheck_MarkerOnlyRules(t *testing.T) {
	exe := checkProgram(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(up.Close)

	postCheck := func(t *testing.T, srv *httptest.Server, names []string) fleet.ToolServerCheck {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"agentSpec": map[string]any{"name": "pilot", "mcpServers": names},
		})
		req, err := http.NewRequest(http.MethodPost,
			srv.URL+"/v1/machines/test-machine/runtimes/"+string(DefaultRuntime)+"/tool-servers/check",
			strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer t")
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		answer, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d %s", resp.StatusCode, answer)
		}
		var got fleet.ToolServerCheck
		if err := json.Unmarshal(answer, &got); err != nil {
			t.Fatalf("answer %s: %v", answer, err)
		}
		return got
	}
	rowOf := func(t *testing.T, got fleet.ToolServerCheck, name string) fleet.ToolServerRow {
		t.Helper()
		for _, row := range got.Servers {
			if row.Name == name {
				return row
			}
		}
		t.Fatalf("answer has no row %q: %+v", name, got.Servers)
		return fleet.ToolServerRow{}
	}
	depends := fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerDependsOnMarker}

	t.Run("server selectors and credential entries", func(t *testing.T) {
		clock := &checkClock{now: time.Unix(1_800_000_000, 0)}
		servers := checkServers(t, map[string]any{
			"markerOnly":     localServerDef(exe, map[string]any{"markers": []string{"m1"}}, nil),
			"agentAndMarker": localServerDef(exe, map[string]any{"agents": []string{"someone-else"}, "markers": []string{"m1"}}, nil),
			"gated": remoteServerDef(up.URL+"/mcp", map[string]any{"agents": []string{"pilot"}},
				map[string]string{"Authorization": "Bearer {env:GATED_TOKEN}"}),
			"plain": localServerDef(exe, map[string]any{"agents": []string{"pilot"}}, nil),
		})
		entries := []sessionenv.Entry{{
			Name: "GATED_TOKEN", FromFile: checkValueFile(t, "usable"),
			AppliesTo: sessionenv.Scope{Markers: []string{"m2"}},
		}}
		d := newCheckDriver(t, clock, servers, WithSessionEnv(entries))
		d.baseURL = "http://127.0.0.1:1"
		d.deadline = 2 * time.Second
		svc := service.New("test-machine")
		if err := svc.RegisterLocalDriver(DefaultRuntime, d); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: "t"}))
		t.Cleanup(srv.Close)

		got := postCheck(t, srv, []string{"markerOnly", "agentAndMarker", "gated", "plain", "wiki"})

		for _, name := range []string{"markerOnly", "agentAndMarker"} {
			row := rowOf(t, got, name)
			if row.Available != depends {
				t.Errorf("%s available = %+v, want depends-on-marker", name, row.Available)
			}
			if row.Reachable != depends {
				t.Errorf("%s reachable = %+v, want depends-on-marker", name, row.Reachable)
			}
		}
		gated := rowOf(t, got, "gated")
		if gated.Available.State != fleet.ToolServerStateYes {
			t.Errorf("gated available = %+v, want yes (the server applies with or without a marker)", gated.Available)
		}
		if gated.Reachable != depends {
			t.Errorf("gated reachable = %+v, want depends-on-marker", gated.Reachable)
		}
		plain := rowOf(t, got, "plain")
		if plain.Available.State != fleet.ToolServerStateYes {
			t.Errorf("plain available = %+v, want yes", plain.Available)
		}
		if plain.Reachable.State != fleet.ToolServerStateYes || plain.Reachable.Evidence != fleet.ToolServerEvidenceProgramFound {
			t.Errorf("plain reachable = %+v, want yes/program-found", plain.Reachable)
		}
		wiki := rowOf(t, got, "wiki")
		if wiki.Available.State != fleet.ToolServerStateNo || wiki.Available.Reason != fleet.ReasonToolServerNotConfigured {
			t.Errorf("wiki available = %+v, want no/not-configured", wiki.Available)
		}
		if wiki.Reachable.State != fleet.ToolServerStateNotKnown || wiki.Reachable.Reason != fleet.ReasonToolServerNotAvailable {
			t.Errorf("wiki reachable = %+v, want not-known/not-available", wiki.Reachable)
		}
	})

	policyCheck := func(t *testing.T, policy createpolicy.Policy) fleet.ToolServerCheck {
		t.Helper()
		servers := checkServers(t, map[string]any{
			"cards": localServerDef(exe, map[string]any{"agents": []string{"pilot"}}, nil),
		})
		d := newCheckDriver(t, nil, servers)
		d.baseURL = "http://127.0.0.1:1"
		d.deadline = 2 * time.Second
		svc := service.New("test-machine")
		if err := svc.RegisterLocalDriver(DefaultRuntime, d); err != nil {
			t.Fatal(err)
		}
		if err := svc.SetCreatePolicy(policy); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: "t"}))
		t.Cleanup(srv.Close)
		return postCheck(t, srv, []string{"cards"})
	}

	t.Run("operator access rule scoped by markers", func(t *testing.T) {
		got := policyCheck(t, createpolicy.Policy{{
			AppliesTo: sessionenv.Scope{Markers: []string{"m"}},
			Access:    fleet.AgentAccessSandboxed,
		}})
		row := rowOf(t, got, "cards")
		if row.Available != depends || row.Reachable != depends {
			t.Errorf("row = %+v, want depends-on-marker on both fields", row)
		}
	})

	t.Run("operator sandbox rule scoped by markers", func(t *testing.T) {
		got := policyCheck(t, createpolicy.Policy{{
			AppliesTo: sessionenv.Scope{Markers: []string{"m"}},
			Sandbox: &createpolicy.SandboxRule{
				Mode: createpolicy.SandboxRequired,
				Spec: fleet.SandboxSpec{Network: fleet.SandboxNetworkClosed},
			},
		}})
		row := rowOf(t, got, "cards")
		if row.Available != depends || row.Reachable != depends {
			t.Errorf("row = %+v, want depends-on-marker on both fields", row)
		}
	})
}

// muster #1040 oracle: a marked secret is in no answer, log line, event or
// state file, also when the check fails, locally and through a peer.

const (
	noMarkSecret = "Zx9MarkQ7"
	noMarkHeader = "X-" + noMarkSecret
)

type markLockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *markLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *markLockedBuffer) printf(format string, args ...any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fmt.Fprintf(&b.buf, format+"\n", args...)
}

func (b *markLockedBuffer) bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

type markSource struct {
	where string
	data  []byte
}

func markScan(mark string, sources []markSource) []string {
	var hits []string
	for _, s := range sources {
		if bytes.Contains(s.data, []byte(mark)) {
			hits = append(hits, s.where)
		}
	}
	return hits
}

type markDir struct {
	label string
	path  string
	skip  map[string]bool
}

func markScanDirs(t *testing.T, mark string, dirs []markDir) []string {
	t.Helper()
	var sources []markSource
	for _, d := range dirs {
		if d.path == "" {
			continue
		}
		err := filepath.WalkDir(d.path, func(path string, de fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			sources = append(sources, markSource{where: d.label + " path " + path, data: []byte(path)})
			if de.IsDir() || d.skip[de.Name()] {
				return nil
			}
			raw, rerr := os.ReadFile(path)
			if rerr == nil {
				sources = append(sources, markSource{where: d.label + " file " + path, data: raw})
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walking %s: %v", d.label, err)
		}
	}
	return markScan(mark, sources)
}

type markRecorder struct {
	mu      sync.Mutex
	headers []http.Header
	paths   []string
	raw     []string
}

func (m *markRecorder) hit(r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.headers = append(m.headers, r.Header.Clone())
	m.paths = append(m.paths, r.URL.Path)
}

func (m *markRecorder) rawHit(b []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := string(b)
	m.raw = append(m.raw, s)
	if i := strings.IndexByte(s, ' '); i >= 0 {
		rest := s[i+1:]
		if j := strings.IndexByte(rest, ' '); j >= 0 {
			m.paths = append(m.paths, rest[:j])
		}
	}
}

func (m *markRecorder) hits() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.paths) + len(m.raw)
}

func (m *markRecorder) assertClean(t *testing.T) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, h := range m.headers {
		for k := range h {
			if strings.EqualFold(k, "Authorization") {
				t.Error("a tool server request carried an Authorization header")
			}
			if strings.EqualFold(k, noMarkHeader) {
				t.Errorf("a tool server request carried the configured header %q", noMarkHeader)
			}
		}
	}
	for _, raw := range m.raw {
		for _, line := range strings.Split(raw, "\r\n")[1:] {
			low := strings.ToLower(line)
			if strings.HasPrefix(low, "authorization:") {
				t.Error("a tool server request carried an Authorization header")
			}
			if strings.HasPrefix(low, strings.ToLower(noMarkHeader)+":") {
				t.Errorf("a tool server request carried the configured header %q", noMarkHeader)
			}
		}
	}
	if len(m.paths) > 0 {
		seen := false
		for _, p := range m.paths {
			if strings.Contains(p, noMarkSecret) {
				seen = true
				break
			}
		}
		if !seen {
			t.Errorf("no tool server request carried the mark in its URL path: %v", m.paths)
		}
	}
}

type markRemote struct {
	url     string
	rec     *markRecorder
	release func()
	extra   func(t *testing.T)
}

type markCase struct {
	name    string
	timeout bool
	missing bool
	remote  func(t *testing.T) markRemote
}

func markRawServer(t *testing.T, reply string, rec *markRecorder) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 4096)
		n, _ := conn.Read(buf)
		if n > 0 && rec != nil {
			rec.rawHit(buf[:n])
		}
		_, _ = conn.Write([]byte(reply))
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return "http://" + ln.Addr().String() + "/" + noMarkSecret + "/mcp"
}

func markStatusServer(t *testing.T, status int, body string, rec *markRecorder) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rec != nil {
			rec.hit(r)
		}
		w.WriteHeader(status)
		if body != "" {
			_, _ = io.WriteString(w, body)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/" + noMarkSecret + "/mcp"
}

func markLocalDef(exe string) map[string]any {
	return map[string]any{
		"type":    "local",
		"command": []string{exe, "--flag=" + noMarkSecret},
		"environment": map[string]string{
			noMarkSecret + "_VAR": "{env:" + noMarkSecret + "_LOCAL}",
		},
		"appliesTo": map[string]any{"agents": []string{"pilot"}},
	}
}

func markRemoteDef(rawURL string) map[string]any {
	return map[string]any{
		"type": "remote",
		"url":  rawURL,
		"headers": map[string]string{
			noMarkHeader: "Bearer {env:" + noMarkSecret + "_TOKEN}",
		},
		"appliesTo": map[string]any{"agents": []string{"pilot"}},
	}
}

func markEnv(t *testing.T) []sessionenv.Entry {
	t.Helper()
	return []sessionenv.Entry{
		{Name: noMarkSecret + "_TOKEN", FromFile: checkValueFile(t, "token-"+noMarkSecret+"-value")},
		{Name: noMarkSecret + "_LOCAL", FromFile: checkValueFile(t, "local-"+noMarkSecret+"-value")},
	}
}

func markPost(t *testing.T, srv *httptest.Server, machine string, body map[string]any, headers map[string]string) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost,
		srv.URL+"/v1/machines/"+machine+"/runtimes/"+string(DefaultRuntime)+"/tool-servers/check",
		bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer t")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, answer
}

func markWatch(t *testing.T, srv *httptest.Server) []byte {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/sessions/watch?since=0&wait=0&scope=local", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer t")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("watch status = %d %s", resp.StatusCode, raw)
	}
	return raw
}

func TestToolServerCheck_NoMarkAnywhere(t *testing.T) {
	t.Run("the scanner finds a planted mark", func(t *testing.T) {
		if hits := markScan(noMarkSecret, []markSource{{where: "answer", data: []byte("prefix " + noMarkSecret + " suffix")}}); len(hits) != 1 {
			t.Fatalf("scanner on answer = %v, want one hit", hits)
		}
		var global markLockedBuffer
		prev := log.Writer()
		log.SetOutput(&global)
		log.Printf("planted %s", noMarkSecret)
		log.SetOutput(prev)
		if hits := markScan(noMarkSecret, []markSource{{where: "global logger", data: global.bytes()}}); len(hits) != 1 {
			t.Fatalf("scanner on global logger = %v, want one hit", hits)
		}
		var sink markLockedBuffer
		sink.printf("planted %s", noMarkSecret)
		if hits := markScan(noMarkSecret, []markSource{{where: "driver log", data: sink.bytes()}}); len(hits) != 1 {
			t.Fatalf("scanner on driver log = %v, want one hit", hits)
		}
		dir := t.TempDir()
		planted := filepath.Join(dir, "planted-"+noMarkSecret)
		if err := os.WriteFile(planted, []byte("value "+noMarkSecret), 0o600); err != nil {
			t.Fatal(err)
		}
		if hits := markScanDirs(t, noMarkSecret, []markDir{{label: "state", path: dir}}); len(hits) == 0 {
			t.Fatal("scanner found no planted mark in the state directory")
		}
		if err := os.Remove(planted); err != nil {
			t.Fatal(err)
		}
		if hits := markScanDirs(t, noMarkSecret, []markDir{{label: "state", path: dir}}); len(hits) != 0 {
			t.Fatalf("scanner on a clean state directory = %v, want none", hits)
		}
		payload := []byte(`{"cursor":0,"epoch":"e","events":[{"kind":"session.created","payload":"` + noMarkSecret + `"}]}`)
		if hits := markScan(noMarkSecret, []markSource{{where: "event stream", data: payload}}); len(hits) != 1 {
			t.Fatalf("scanner on the event stream = %v, want one hit", hits)
		}
	})

	cases := []markCase{
		{name: "success", remote: func(t *testing.T) markRemote {
			rec := &markRecorder{}
			return markRemote{url: markStatusServer(t, http.StatusOK, "", rec), rec: rec}
		}},
		{name: "refused", remote: func(t *testing.T) markRemote {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := ln.Addr().String()
			if err := ln.Close(); err != nil {
				t.Fatal(err)
			}
			return markRemote{url: "http://" + addr + "/" + noMarkSecret + "/mcp"}
		}},
		{name: "timeout", timeout: true, remote: func(t *testing.T) markRemote {
			rec := &markRecorder{}
			releaseCh := make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(releaseCh) }) }
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rec.hit(r)
				<-releaseCh
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			t.Cleanup(release)
			return markRemote{url: srv.URL + "/" + noMarkSecret + "/mcp", rec: rec, release: release}
		}},
		{name: "dns failure", remote: func(t *testing.T) markRemote {
			return markRemote{url: "https://" + noMarkSecret + ".invalid/" + noMarkSecret + "/mcp"}
		}},
		{name: "tls failure", remote: func(t *testing.T) markRemote {
			rec := &markRecorder{}
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rec.hit(r)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			return markRemote{url: srv.URL + "/" + noMarkSecret + "/mcp", rec: rec}
		}},
		{name: "401 with a marked body", remote: func(t *testing.T) markRemote {
			rec := &markRecorder{}
			return markRemote{url: markStatusServer(t, http.StatusUnauthorized, "denied "+noMarkSecret, rec), rec: rec}
		}},
		{name: "502 with a marked body", remote: func(t *testing.T) markRemote {
			rec := &markRecorder{}
			return markRemote{url: markStatusServer(t, http.StatusBadGateway, "bad gateway "+noMarkSecret, rec), rec: rec}
		}},
		{name: "redirect with a marked location", remote: func(t *testing.T) markRemote {
			var targetHits atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targetHits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(target.Close)
			rec := &markRecorder{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rec.hit(r)
				http.Redirect(w, r, target.URL+"/"+noMarkSecret+"/target", http.StatusFound)
			}))
			t.Cleanup(srv.Close)
			return markRemote{
				url: srv.URL + "/" + noMarkSecret + "/mcp",
				rec: rec,
				extra: func(t *testing.T) {
					if n := targetHits.Load(); n != 0 {
						t.Errorf("the redirect target got %d requests, want none", n)
					}
				},
			}
		}},
		{name: "malformed http", remote: func(t *testing.T) markRemote {
			rec := &markRecorder{}
			return markRemote{url: markRawServer(t, "NOT HTTP\r\n\r\n", rec), rec: rec}
		}},
		{name: "extra bytes after the response", remote: func(t *testing.T) markRemote {
			rec := &markRecorder{}
			reply := "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n" + noMarkSecret + " extra\r\n"
			return markRemote{url: markRawServer(t, reply, rec), rec: rec}
		}},
		{name: "missing program", missing: true, remote: func(t *testing.T) markRemote {
			rec := &markRecorder{}
			return markRemote{url: markStatusServer(t, http.StatusOK, "", rec), rec: rec}
		}},
	}

	for _, tc := range cases {
		for _, throughPeer := range []bool{false, true} {
			name := tc.name + "/local"
			if throughPeer {
				name = tc.name + "/through a peer"
			}
			t.Run(name, func(t *testing.T) {
				rem := tc.remote(t)
				sentinel := filepath.Join(t.TempDir(), "ran")
				exePath := filepath.Join(t.TempDir(), noMarkSecret+"-prog")
				if !tc.missing {
					body := "#!/bin/sh\ntouch '" + sentinel + "'\n"
					if err := os.WriteFile(exePath, []byte(body), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				stateDir := t.TempDir()
				sessionRoot := t.TempDir()
				logSink := &markLockedBuffer{}
				deadline := 2 * time.Second
				if throughPeer && tc.timeout {
					deadline = 120 * time.Millisecond
				}
				servers := checkServers(t, map[string]any{
					"local":  markLocalDef(exePath),
					"remote": markRemoteDef(rem.url),
				})
				d := newCheckDriver(t, nil, servers,
					WithSessionEnv(markEnv(t)),
					WithStateDir(stateDir),
					WithSessionRoot(sessionRoot),
					WithLogf(logSink.printf),
				)
				d.subs = map[*subscription]struct{}{}
				d.baseURL = "http://127.0.0.1:1"
				d.deadline = deadline

				logBuf := &markLockedBuffer{}
				prev := log.Writer()
				log.SetOutput(logBuf)
				t.Cleanup(func() { log.SetOutput(prev) })

				body := map[string]any{
					"agentSpec": map[string]any{"name": "pilot", "mcpServers": []string{"local", "remote"}},
				}
				headers := map[string]string{}
				if !throughPeer && tc.timeout {
					headers["Fleet-Deadline-Ms"] = "40"
				}
				var raw []byte
				var homeSrv, peerSrv *httptest.Server
				if throughPeer {
					peer := service.New("peerbox")
					if err := peer.RegisterLocalDriver(DefaultRuntime, d); err != nil {
						t.Fatal(err)
					}
					peerSrv = httptest.NewServer(service.NewMux(peer, service.Config{Token: "t", AllowPeerRelay: true}))
					t.Cleanup(peerSrv.Close)
					home := service.New("homebox")
					if err := home.RegisterPeerDriver("peerbox", remote.New("peerbox", peerSrv.URL,
						remote.WithSelf("homebox"), remote.WithIdentity("t"))); err != nil {
						t.Fatal(err)
					}
					homeSrv = httptest.NewServer(service.NewMux(home, service.Config{Token: "t"}))
					t.Cleanup(homeSrv.Close)
					code, answer := markPost(t, homeSrv, "peerbox", body, nil)
					if code != http.StatusOK {
						t.Fatalf("status = %d %s", code, answer)
					}
					raw = answer
				} else {
					svc := service.New("testbox")
					if err := svc.RegisterLocalDriver(DefaultRuntime, d); err != nil {
						t.Fatal(err)
					}
					homeSrv = httptest.NewServer(service.NewMux(svc, service.Config{Token: "t"}))
					t.Cleanup(homeSrv.Close)
					code, answer := markPost(t, homeSrv, "testbox", body, headers)
					if code != http.StatusOK {
						t.Fatalf("status = %d %s", code, answer)
					}
					raw = answer
				}

				if tc.timeout && rem.release != nil {
					rem.release()
				}
				waitCheckDone(t, d, "remote")
				if rem.extra != nil {
					rem.extra(t)
				}
				if rem.rec != nil {
					rem.rec.assertClean(t)
				}
				if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
					t.Errorf("the local program ran: %v", err)
				}

				var got fleet.ToolServerCheck
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatalf("answer %s: %v", raw, err)
				}
				if len(got.Servers) != 2 {
					t.Fatalf("rows = %+v, want two", got.Servers)
				}
				for _, row := range got.Servers {
					if tc.timeout && row.Name == "remote" {
						if row.Reachable.State != fleet.ToolServerStateNotKnown ||
							row.Reachable.Reason != fleet.ReasonToolServerTimedOut {
							t.Errorf("timeout row = %+v, want not-known/timed-out", row.Reachable)
						}
					}
					if tc.missing && row.Name == "local" {
						if row.Reachable.State != fleet.ToolServerStateNo ||
							row.Reachable.Reason != fleet.ReasonToolServerProgramMissing {
							t.Errorf("missing program row = %+v, want no/program-missing", row.Reachable)
						}
					}
				}

				sources := []markSource{
					{where: "answer", data: raw},
					{where: "global logger", data: logBuf.bytes()},
					{where: "driver log", data: logSink.bytes()},
					{where: "home event stream", data: markWatch(t, homeSrv)},
				}
				if peerSrv != nil {
					sources = append(sources, markSource{where: "peer event stream", data: markWatch(t, peerSrv)})
				}
				hits := markScan(noMarkSecret, sources)
				hits = append(hits, markScanDirs(t, noMarkSecret, []markDir{
					{label: "stateDir", path: stateDir},
					{label: "sessionRoot", path: sessionRoot},
				})...)
				if len(hits) > 0 {
					t.Errorf("the mark %q leaked into: %s", noMarkSecret, strings.Join(hits, ", "))
				}
			})
		}
	}
}
