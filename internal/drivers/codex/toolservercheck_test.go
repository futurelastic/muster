//go:build !windows

package codex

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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/sessionenv"
	"github.com/futurelastic/muster/internal/toolserver"
)

func checkLimits() limits {
	l := quick()
	l.rehost = 30 * time.Second
	return l
}

func openCheckDriver(t *testing.T, r *rig, mutate func(*Config)) (*Driver, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	cfg := r.config(checkLimits())
	cfg.Guard = r.guard(theGuard)
	var hostCalls, problemCalls atomic.Int32
	cfg.host = func() (*fleet.SandboxSupport, string) {
		hostCalls.Add(1)
		return &fleet.SandboxSupport{Mechanism: "test-mechanism"}, ""
	}
	cfg.problem = func() string {
		problemCalls.Add(1)
		return ""
	}
	if mutate != nil {
		mutate(&cfg)
	}
	d, err := New(cfg)
	must(t, err)
	t.Cleanup(func() { _ = d.Shutdown() })
	readDone(t, d)
	return d, &hostCalls, &problemCalls
}

func checkSpec(marker string, names ...string) fleet.SessionSpec {
	return fleet.SessionSpec{
		Marker:  marker,
		Sandbox: &fleet.SandboxSpec{},
		AgentSpec: &fleet.AgentSpec{
			Name:       "pilot",
			McpServers: names,
		},
	}
}

// outsideSelectorPart is a configured local server whose appliesTo names
// another agent, so it is configured but outside the selector for pilot.
func outsideSelectorPart(r *rig, name, logPath string) string {
	part := localServerPart(r, name, logPath, "plain")
	return strings.Replace(part, `"appliesTo":{"permissionModes":["default","bypass"]}`,
		`"appliesTo":{"agents":["someone-else"]}`, 1)
}

func TestToolServerCheck_CodexAnswersAvailabilityOnly(t *testing.T) {
	r := newRig(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	logPath := filepath.Join(t.TempDir(), "local.log")
	cfgServers := parseServers(t,
		localServerPart(r, "cards", logPath, "plain"),
		remoteServerPart("issues", srv.URL, "Authorization", "ISSUES_TOKEN"),
		outsideSelectorPart(r, "other", logPath),
	)
	d, _, _ := openCheckDriver(t, r, func(c *Config) { c.ToolServers = cfgServers })

	spec := checkSpec("", "cards", "issues", "wiki", "other")
	got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{spec})
	if len(got) != 1 || got[0].Refused {
		t.Fatalf("result = %+v, want one answered session", got)
	}
	want := []fleet.ToolServerRow{
		{Name: "cards", Available: fleet.ToolServerJudgement{State: fleet.ToolServerStateYes},
			Reachable: fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerRuntimeCannotTell}},
		{Name: "issues", Available: fleet.ToolServerJudgement{State: fleet.ToolServerStateYes},
			Reachable: fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerRuntimeCannotTell}},
		{Name: "wiki", Available: fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerNotConfigured},
			Reachable: fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerNotAvailable}},
		{Name: "other", Available: fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerOutsideSelector},
			Reachable: fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerNotAvailable}},
	}
	if len(got[0].Rows) != len(want) {
		t.Fatalf("rows = %d, want %d: %+v", len(got[0].Rows), len(want), got[0].Rows)
	}
	for i := range want {
		if got[0].Rows[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, got[0].Rows[i], want[i])
		}
	}
	if hits.Load() != 0 {
		t.Errorf("the remote server got %d requests, want none", hits.Load())
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Errorf("the local program ran: log %v", err)
	}
	if len(r.starts()) != 0 {
		t.Errorf("the check started %d processes, want none", len(r.starts()))
	}
	for _, s := range []fleet.SessionSpec{spec, checkSpec("anything-else", "cards")} {
		if got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{s}); len(got) != 1 || got[0].Refused {
			t.Errorf("a marker %q changed the answer: %+v", s.Marker, got)
		}
	}

	t.Run("through a peer", func(t *testing.T) {
		peer := service.New("peerbox")
		if err := peer.RegisterLocalDriver("codex", d); err != nil {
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

		body := `{"agentSpec":{"name":"pilot","mcpServers":["cards","issues","wiki","other"]},"sandbox":{}}`
		req, err := http.NewRequest(http.MethodPost,
			homeSrv.URL+"/v1/machines/peerbox/runtimes/codex/tool-servers/check", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer t")
		req.Header.Set("Content-Type", "application/json")
		resp, err := homeSrv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d %s", resp.StatusCode, raw)
		}
		var got fleet.ToolServerCheck
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("answer %s: %v", raw, err)
		}
		if got.Machine != "peerbox" || got.Runtime != "codex" || len(got.Servers) != len(want) {
			t.Fatalf("answer = %+v, want four rows on peerbox/codex", got)
		}
		for i := range want {
			if got.Servers[i] != want[i] {
				t.Errorf("row %d = %+v, want %+v", i, got.Servers[i], want[i])
			}
		}
		if hits.Load() != 0 {
			t.Errorf("the remote server got %d requests through the peer, want none", hits.Load())
		}
		if _, err := os.Stat(logPath); !os.IsNotExist(err) {
			t.Errorf("the local program ran through the peer: log %v", err)
		}
	})
}

func TestToolServerCheck_RefusesWhatCreateRefuses(t *testing.T) {
	r := newRig(t)
	d, _, _ := openCheckDriver(t, r, nil)
	closed := fleet.SandboxSpec{Network: fleet.SandboxNetworkClosed}
	withCache := fleet.SandboxSpec{PackageCache: &fleet.SandboxPackageCache{Path: fleet.AbsolutePath(t.TempDir())}}
	invalidSandbox := fleet.SandboxSpec{Network: "bogus"}
	base := func() fleet.SessionSpec {
		return fleet.SessionSpec{
			Sandbox:   &fleet.SandboxSpec{},
			AgentSpec: &fleet.AgentSpec{Name: "pilot", McpServers: []string{"cards"}},
		}
	}
	for _, tc := range []struct {
		name    string
		change  func(*fleet.SessionSpec)
		refused bool
	}{
		{"valid", func(*fleet.SessionSpec) {}, false},
		{"access allow", func(s *fleet.SessionSpec) { s.AgentSpec.Access = fleet.AgentAccessAllow }, true},
		{"access ask without sandbox", func(s *fleet.SessionSpec) {
			s.AgentSpec.Access = fleet.AgentAccessAsk
			s.Sandbox = nil
		}, true},
		{"no sandbox", func(s *fleet.SessionSpec) { s.Sandbox = nil }, true},
		{"malformed sandbox", func(s *fleet.SessionSpec) { s.Sandbox = &invalidSandbox }, true},
		{"closed network", func(s *fleet.SessionSpec) { s.Sandbox = &closed }, true},
		{"package cache", func(s *fleet.SessionSpec) { s.Sandbox = &withCache }, true},
		{"unknown permission mode", func(s *fleet.SessionSpec) { s.PermissionMode = "nope" }, true},
		{"default mode", func(s *fleet.SessionSpec) { s.PermissionMode = string(fleet.PermissionModeDefault) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := base()
			tc.change(&spec)
			got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{spec})
			if len(got) != 1 || got[0].Refused != tc.refused {
				t.Fatalf("result = %+v, want refused=%v", got, tc.refused)
			}
		})
	}
}

func TestToolServerCheck_TakesNoHostMeasurement(t *testing.T) {
	t.Run("host can confine", func(t *testing.T) {
		r := newRig(t)
		d, hostCalls, problemCalls := openCheckDriver(t, r, func(c *Config) {
			c.SessionEnv = []sessionenv.Entry{
				{Name: "ONE", FromFile: write(t, "one"), AppliesTo: sessionenv.Scope{Markers: []string{"m1"}}},
				{Name: "TWO", FromFile: write(t, "two"), AppliesTo: sessionenv.Scope{Markers: []string{"m2"}}},
			}
		})
		if hostCalls.Load() != 1 || problemCalls.Load() != 1 {
			t.Fatalf("start counted host=%d problem=%d, want one each", hostCalls.Load(), problemCalls.Load())
		}
		without := checkSpec("m1", "cards")
		without.Sandbox = nil
		sessions := []fleet.SessionSpec{
			checkSpec("", "cards"),
			checkSpec("m1", "cards"),
			checkSpec("m2", "cards"),
			checkSpec("m1", "cards"),
			without,
		}
		_ = d.CheckToolServers(context.Background(), sessions)
		if hostCalls.Load() != 1 || problemCalls.Load() != 1 {
			t.Fatalf("the check measured the host: host=%d problem=%d", hostCalls.Load(), problemCalls.Load())
		}
		if _, _, refused := d.RuntimeRefusal(context.Background()); refused {
			t.Fatal("RuntimeRefusal refused on a host that can confine")
		}
		if hostCalls.Load() != 1 || problemCalls.Load() != 1 {
			t.Fatalf("RuntimeRefusal measured the host: host=%d problem=%d", hostCalls.Load(), problemCalls.Load())
		}
		if _, err := d.checkSandbox(&fleet.SandboxSpec{}); err != nil {
			t.Fatalf("checkSandbox: %v", err)
		}
		if hostCalls.Load() != 2 {
			t.Fatalf("checkSandbox host calls = %d, want 2 (the counter must be wired)", hostCalls.Load())
		}
	})

	t.Run("host cannot confine", func(t *testing.T) {
		r := newRig(t)
		cfg := r.config(checkLimits())
		cfg.Guard = r.guard(theGuard)
		var hostCalls atomic.Int32
		cfg.host = func() (*fleet.SandboxSupport, string) {
			hostCalls.Add(1)
			return nil, "no sandbox here"
		}
		d, err := New(cfg)
		must(t, err)
		t.Cleanup(func() { _ = d.Shutdown() })
		readDone(t, d)
		if hostCalls.Load() != 1 {
			t.Fatalf("start counted %d host calls, want 1", hostCalls.Load())
		}
		_ = d.CheckToolServers(context.Background(), []fleet.SessionSpec{checkSpec("", "cards")})
		_, why, refused := d.RuntimeRefusal(context.Background())
		if !refused || !strings.Contains(why, "no sandbox here") {
			t.Fatalf("RuntimeRefusal = %q refused=%v, want a refusal with the host's reason", why, refused)
		}
		if hostCalls.Load() != 1 {
			t.Fatalf("a check or RuntimeRefusal measured the host again: %d", hostCalls.Load())
		}
		if _, err := d.checkSandbox(&fleet.SandboxSpec{}); err == nil {
			t.Fatal("checkSandbox accepted a host that cannot confine")
		}
		if hostCalls.Load() != 2 {
			t.Fatalf("checkSandbox host calls = %d, want 2", hostCalls.Load())
		}
	})
}

func TestCreate_ToolServerCheckAgrees(t *testing.T) {
	r, cfg := sessionRig(t)
	logPath := filepath.Join(t.TempDir(), "local.log")
	cfg.ToolServers = parseServers(t,
		localServerPart(r, "cards", logPath, "plain"),
		outsideSelectorPart(r, "other", logPath),
	)
	d := open(t, cfg)
	// The local server's program lives in the package, so the sandbox reads it
	// without the working folder being one the session could write.
	cwd := t.TempDir()
	base := func() fleet.SessionSpec {
		return fleet.SessionSpec{
			Cwd:       fleet.AbsolutePath(cwd),
			Sandbox:   &fleet.SandboxSpec{ReadPaths: []fleet.AbsolutePath{fleet.AbsolutePath(r.pkg)}},
			AgentSpec: &fleet.AgentSpec{Name: "pilot", McpServers: []string{"cards"}},
		}
	}
	closed := fleet.SandboxSpec{Network: fleet.SandboxNetworkClosed, ReadPaths: []fleet.AbsolutePath{fleet.AbsolutePath(r.pkg)}}
	withCache := fleet.SandboxSpec{PackageCache: &fleet.SandboxPackageCache{Path: fleet.AbsolutePath(t.TempDir())}, ReadPaths: []fleet.AbsolutePath{fleet.AbsolutePath(r.pkg)}}
	invalidSandbox := fleet.SandboxSpec{Network: "bogus"}
	for _, tc := range []struct {
		name        string
		change      func(*fleet.SessionSpec)
		refused     bool
		wantReasons []fleet.ToolServerReason // per name; empty means available yes
	}{
		{"valid", func(*fleet.SessionSpec) {}, false, nil},
		{"access allow", func(s *fleet.SessionSpec) { s.AgentSpec.Access = fleet.AgentAccessAllow }, true, nil},
		{"access ask without sandbox", func(s *fleet.SessionSpec) {
			s.AgentSpec.Access = fleet.AgentAccessAsk
			s.Sandbox = nil
		}, true, nil},
		{"no sandbox", func(s *fleet.SessionSpec) { s.Sandbox = nil }, true, nil},
		{"malformed sandbox", func(s *fleet.SessionSpec) { s.Sandbox = &invalidSandbox }, true, nil},
		{"closed network", func(s *fleet.SessionSpec) { s.Sandbox = &closed }, true, nil},
		{"package cache", func(s *fleet.SessionSpec) { s.Sandbox = &withCache }, true, nil},
		{"unknown permission mode", func(s *fleet.SessionSpec) { s.PermissionMode = "nope" }, true, nil},
		{"not configured", func(s *fleet.SessionSpec) { s.AgentSpec.McpServers = []string{"wiki"} }, false, []fleet.ToolServerReason{fleet.ReasonToolServerNotConfigured}},
		{"outside selector", func(s *fleet.SessionSpec) { s.AgentSpec.McpServers = []string{"other"} }, false, []fleet.ToolServerReason{fleet.ReasonToolServerOutsideSelector}},
		{"known and unknown", func(s *fleet.SessionSpec) { s.AgentSpec.McpServers = []string{"cards", "wiki"} }, false, []fleet.ToolServerReason{"", fleet.ReasonToolServerNotConfigured}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := base()
			tc.change(&spec)
			res := d.CheckToolServers(context.Background(), []fleet.SessionSpec{spec})
			if len(res) != 1 {
				t.Fatalf("results = %d, want 1", len(res))
			}
			_, admitErr := d.admit(spec)
			if res[0].Refused != tc.refused {
				t.Fatalf("check refused = %v, want %v", res[0].Refused, tc.refused)
			}
			if tc.refused {
				if admitErr == nil {
					t.Fatal("the check refused what the create admits")
				}
				return
			}
			if len(res[0].Rows) != len(spec.AgentSpec.McpServers) {
				t.Fatalf("rows = %d, want %d", len(res[0].Rows), len(spec.AgentSpec.McpServers))
			}
			refusedName := false
			for i, row := range res[0].Rows {
				want := fleet.ToolServerJudgement{State: fleet.ToolServerStateYes}
				if i < len(tc.wantReasons) && tc.wantReasons[i] != "" {
					want = fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: tc.wantReasons[i]}
					refusedName = true
				}
				if row.Available != want {
					t.Errorf("row %d available = %+v, want %+v", i, row.Available, want)
				}
				wantReach := fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerRuntimeCannotTell}
				if want.State == fleet.ToolServerStateNo {
					wantReach = fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerNotAvailable}
				}
				if row.Reachable != wantReach {
					t.Errorf("row %d reachable = %+v, want %+v", i, row.Reachable, wantReach)
				}
			}
			if (admitErr != nil) != refusedName {
				t.Fatalf("admit err = %v, check rows = %+v: create and check disagree", admitErr, res[0].Rows)
			}
			if refusedName && !strings.Contains(admitErr.Error(), "mcpServers") {
				t.Fatalf("admit refused for another cause: %v", admitErr)
			}
		})
	}
}

// muster #1040 oracle: a marked secret is in no answer, log line, event or
// state file, also when the remote server or local program is broken, locally
// and through a peer. Codex's check answers availability only and contacts
// nothing, so every marked server stays untouched.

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

type markCase struct {
	name    string
	missing bool
	remote  func(t *testing.T) (string, *markRecorder)
}

func codexMarkServers(t *testing.T, exe, rawURL string) toolserver.Set {
	t.Helper()
	local := map[string]any{
		"type":    "local",
		"command": []string{exe, "--flag=" + noMarkSecret},
		"environment": map[string]string{
			noMarkSecret + "_VAR": "{env:" + noMarkSecret + "_LOCAL}",
		},
		"appliesTo": map[string]any{"agents": []string{"pilot"}},
	}
	remoteDef := map[string]any{
		"type": "remote",
		"url":  rawURL,
		"headers": map[string]string{
			noMarkHeader: "Bearer {env:" + noMarkSecret + "_TOKEN}",
		},
		"appliesTo": map[string]any{"agents": []string{"pilot"}},
	}
	raw, err := json.Marshal(map[string]any{"local": local, "remote": remoteDef})
	if err != nil {
		t.Fatal(err)
	}
	set, err := ParseCodexToolServers(raw)
	must(t, err)
	return set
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
		{name: "success", remote: func(t *testing.T) (string, *markRecorder) {
			rec := &markRecorder{}
			return markStatusServer(t, http.StatusOK, "", rec), rec
		}},
		{name: "refused", remote: func(t *testing.T) (string, *markRecorder) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := ln.Addr().String()
			if err := ln.Close(); err != nil {
				t.Fatal(err)
			}
			return "http://" + addr + "/" + noMarkSecret + "/mcp", nil
		}},
		{name: "timeout", remote: func(t *testing.T) (string, *markRecorder) {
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
			return srv.URL + "/" + noMarkSecret + "/mcp", rec
		}},
		{name: "dns failure", remote: func(t *testing.T) (string, *markRecorder) {
			return "https://" + noMarkSecret + ".invalid/" + noMarkSecret + "/mcp", nil
		}},
		{name: "tls failure", remote: func(t *testing.T) (string, *markRecorder) {
			rec := &markRecorder{}
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rec.hit(r)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			return srv.URL + "/" + noMarkSecret + "/mcp", rec
		}},
		{name: "401 with a marked body", remote: func(t *testing.T) (string, *markRecorder) {
			rec := &markRecorder{}
			return markStatusServer(t, http.StatusUnauthorized, "denied "+noMarkSecret, rec), rec
		}},
		{name: "502 with a marked body", remote: func(t *testing.T) (string, *markRecorder) {
			rec := &markRecorder{}
			return markStatusServer(t, http.StatusBadGateway, "bad gateway "+noMarkSecret, rec), rec
		}},
		{name: "redirect with a marked location", remote: func(t *testing.T) (string, *markRecorder) {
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
			t.Cleanup(func() {
				if n := targetHits.Load(); n != 0 {
					t.Errorf("the redirect target got %d requests, want none", n)
				}
			})
			return srv.URL + "/" + noMarkSecret + "/mcp", rec
		}},
		{name: "malformed http", remote: func(t *testing.T) (string, *markRecorder) {
			rec := &markRecorder{}
			return markRawServer(t, "NOT HTTP\r\n\r\n", rec), rec
		}},
		{name: "extra bytes after the response", remote: func(t *testing.T) (string, *markRecorder) {
			rec := &markRecorder{}
			reply := "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n" + noMarkSecret + " extra\r\n"
			return markRawServer(t, reply, rec), rec
		}},
		{name: "missing program", missing: true, remote: func(t *testing.T) (string, *markRecorder) {
			rec := &markRecorder{}
			return markStatusServer(t, http.StatusOK, "", rec), rec
		}},
	}

	for _, tc := range cases {
		for _, throughPeer := range []bool{false, true} {
			name := tc.name + "/local"
			if throughPeer {
				name = tc.name + "/through a peer"
			}
			t.Run(name, func(t *testing.T) {
				rawURL, rec := tc.remote(t)
				sentinel := filepath.Join(t.TempDir(), "ran")
				exePath := filepath.Join(t.TempDir(), noMarkSecret+"-prog")
				if !tc.missing {
					body := "#!/bin/sh\ntouch '" + sentinel + "'\n"
					if err := os.WriteFile(exePath, []byte(body), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				servers := codexMarkServers(t, exePath, rawURL)
				logSink := &markLockedBuffer{}
				r := newRig(t)
				d, _, _ := openCheckDriver(t, r, func(c *Config) {
					c.ToolServers = servers
					c.SessionEnv = []sessionenv.Entry{
						{Name: noMarkSecret + "_TOKEN", FromFile: write(t, "token-"+noMarkSecret+"-value")},
						{Name: noMarkSecret + "_LOCAL", FromFile: write(t, "local-"+noMarkSecret+"-value")},
					}
					c.Logf = logSink.printf
				})

				logBuf := &markLockedBuffer{}
				prev := log.Writer()
				log.SetOutput(logBuf)
				t.Cleanup(func() { log.SetOutput(prev) })

				body := map[string]any{
					"agentSpec": map[string]any{"name": "pilot", "mcpServers": []string{"local", "remote"}},
					"sandbox":   map[string]any{},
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
					code, answer := markPost(t, homeSrv, "testbox", body, nil)
					if code != http.StatusOK {
						t.Fatalf("status = %d %s", code, answer)
					}
					raw = answer
				}

				if rec != nil && rec.hits() != 0 {
					t.Errorf("the remote server got %d requests, want none", rec.hits())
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
					wantAvailable := fleet.ToolServerJudgement{State: fleet.ToolServerStateYes}
					wantReachable := fleet.ToolServerJudgement{
						State:  fleet.ToolServerStateNotKnown,
						Reason: fleet.ReasonToolServerRuntimeCannotTell,
					}
					if row.Available != wantAvailable || row.Reachable != wantReachable {
						t.Errorf("row %s = %+v, want %s yes and reachable runtime-cannot-tell", row.Name, row, row.Available.State)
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
					{label: "state", path: r.state},
					{label: "package", path: r.pkg, skip: map[string]bool{filepath.Base(serverProgram): true}},
				})...)
				if len(hits) > 0 {
					t.Errorf("the mark %q leaked into: %s", noMarkSecret, strings.Join(hits, ", "))
				}
			})
		}
	}
}
