package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #1040: the opencode tool server check. Availability, credentials and
// local files are judged on every call; a remote server gets one
// credential-less GET, shared by every caller, cached briefly, and never
// started. Nothing is measured on a check.

type checkClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *checkClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *checkClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func checkServers(t *testing.T, servers map[string]any) OperatorToolServers {
	t.Helper()
	raw, err := json.Marshal(servers)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseOperatorToolServers(raw)
	if err != nil {
		t.Fatalf("ParseOperatorToolServers: %v", err)
	}
	return got
}

func localServerDef(exe string, applies map[string]any, env map[string]string) map[string]any {
	m := map[string]any{"type": "local", "command": []string{exe}}
	if applies != nil {
		m["appliesTo"] = applies
	}
	if len(env) > 0 {
		m["environment"] = env
	}
	return m
}

func remoteServerDef(url string, applies map[string]any, headers map[string]string) map[string]any {
	m := map[string]any{"type": "remote", "url": url}
	if applies != nil {
		m["appliesTo"] = applies
	}
	if len(headers) > 0 {
		m["headers"] = headers
	}
	return m
}

func newCheckDriver(t *testing.T, clock *checkClock, servers OperatorToolServers, opts ...func(*Driver)) *Driver {
	t.Helper()
	d := &Driver{
		runtime:     DefaultRuntime,
		machine:     "test-machine",
		toolServers: servers,
	}
	if clock != nil {
		d.now = clock.Now
	} else {
		d.now = time.Now
	}
	for _, o := range opts {
		o(d)
	}
	t.Cleanup(func() { d.stopToolServerChecks() })
	return d
}

// declareSandbox seeds the kept capability answer, so Capabilities does not
// measure anything in a test that is not about measuring.
func declareSandbox(d *Driver, ok bool) {
	d.sandbox = &fleet.SandboxSupport{Mechanism: "test-mechanism"}
	m := &d.sandboxMeasured
	m.mu.Lock()
	m.valid = true
	m.answered = ok
	m.at = d.checkNow()
	m.why = ""
	if !ok {
		m.why = "the host cannot confine a session"
	}
	m.mu.Unlock()
}

func checkProgram(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cards")
	body := "#!/bin/sh\nexit 0\n"
	if runtime.GOOS == "windows" {
		body = "not executed by a check"
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func checkValueFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "value")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func reviewerSpec(marker string, names ...string) fleet.SessionSpec {
	return fleet.SessionSpec{
		Marker:    marker,
		AgentSpec: &fleet.AgentSpec{Name: "reviewer", McpServers: names},
	}
}

func waitCheckDone(t *testing.T, d *Driver, name string) {
	t.Helper()
	st := &d.toolChecks
	for {
		st.mu.Lock()
		e := st.inflight[name]
		_, cached := st.results[name]
		stopped := st.stopped
		st.mu.Unlock()
		if e != nil {
			<-e.done
			continue
		}
		if cached || stopped {
			return
		}
		t.Fatalf("no in-flight or cached check for %q", name)
	}
}

func TestToolServerCheck_RefusesWhatCreateRefuses(t *testing.T) {
	exe := checkProgram(t)
	servers := checkServers(t, map[string]any{
		"cards": localServerDef(exe, map[string]any{"permissionModes": []string{"default", "bypass"}}, nil),
	})

	t.Run("permission mode", func(t *testing.T) {
		d := newCheckDriver(t, nil, servers)
		declareSandbox(d, true)
		for _, tc := range []struct {
			name    string
			mode    string
			refused bool
		}{
			{"absent", "", false},
			{"default", string(fleet.PermissionModeDefault), false},
			{"bypass", string(fleet.PermissionModeBypass), false},
			{"unknown", "nope", true},
			{"auto without a guard", string(fleet.PermissionModeAuto), true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				spec := reviewerSpec("", "cards")
				spec.PermissionMode = tc.mode
				got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{spec})
				if len(got) != 1 || got[0].Refused != tc.refused {
					t.Fatalf("result = %+v, want refused=%v", got, tc.refused)
				}
				if tc.refused && len(got[0].Rows) != 0 {
					t.Errorf("a refused session carried rows: %+v", got[0].Rows)
				}
				if !tc.refused && (len(got[0].Rows) != 1 || got[0].Rows[0].Reachable.State != fleet.ToolServerStateYes) {
					t.Errorf("received session rows = %+v", got[0].Rows)
				}
			})
		}
	})

	t.Run("sandbox where none is declared", func(t *testing.T) {
		d := newCheckDriver(t, nil, servers) // sandbox nil: none declared

		withSandbox := reviewerSpec("", "cards")
		withSandbox.Sandbox = &fleet.SandboxSpec{}
		if got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{withSandbox}); len(got) != 1 || !got[0].Refused {
			t.Fatalf("a sandbox on a host declaring none was not refused: %+v", got)
		}
		if got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", "cards")}); len(got) != 1 || got[0].Refused {
			t.Fatalf("a session without a sandbox was refused: %+v", got)
		}

		declared := newCheckDriver(t, nil, servers)
		declareSandbox(declared, true)
		if got := declared.CheckToolServers(context.Background(), []fleet.SessionSpec{withSandbox}); len(got) != 1 || got[0].Refused {
			t.Fatalf("a sandbox on a host declaring one was refused: %+v", got)
		}
	})
}

func TestToolServerCheck_Markers(t *testing.T) {
	exe := checkProgram(t)
	servers := checkServers(t, map[string]any{
		"byMarker": localServerDef(exe, map[string]any{"markers": []string{"blue"}}, nil),
		"byBoth":   localServerDef(exe, map[string]any{"agents": []string{"reviewer"}, "markers": []string{"blue"}}, nil),
		"byAgent":  localServerDef(exe, map[string]any{"agents": []string{"reviewer"}}, nil),
		"byOther":  localServerDef(exe, map[string]any{"agents": []string{"someone-else"}}, nil),
	})
	entries := []sessionenv.Entry{
		{Name: "A", FromFile: checkValueFile(t, "v"), AppliesTo: sessionenv.Scope{Markers: []string{"green"}}},
		{Name: "B", FromFile: checkValueFile(t, "v"), AppliesTo: sessionenv.Scope{Markers: []string{"blue"}}},
		{Name: "C", FromFile: checkValueFile(t, "v"), AppliesTo: sessionenv.Scope{Markers: []string{"blue"}}},
		{Name: "D", FromFile: checkValueFile(t, "v"), AppliesTo: sessionenv.Scope{Runtimes: []string{string(DefaultRuntime)}, Markers: []string{"amber"}}},
		{Name: "E", FromFile: checkValueFile(t, "v"), AppliesTo: sessionenv.Scope{Runtimes: []string{"codex"}, Markers: []string{"not-this-runtime"}}},
	}
	d := newCheckDriver(t, nil, servers, WithSessionEnv(entries))

	got := d.ToolServerCheckMarkers()
	want := []string{"amber", "blue", "green"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("markers = %v, want %v", got, want)
	}
	if empty := newCheckDriver(t, nil, checkServers(t, map[string]any{})).ToolServerCheckMarkers(); len(empty) != 0 {
		t.Errorf("markers without settings = %v, want none", empty)
	}

	names := []string{"byOther", "byAgent", "byBoth", "byMarker"}
	type rowKey struct{ name, state, reason string }
	answer := func(marker string, agent string) []rowKey {
		spec := fleet.SessionSpec{Marker: marker, AgentSpec: &fleet.AgentSpec{Name: agent, McpServers: names}}
		res := d.CheckToolServers(context.Background(), []fleet.SessionSpec{spec})
		if len(res) != 1 || res[0].Refused {
			t.Fatalf("marker=%q agent=%q result = %+v", marker, agent, res)
		}
		out := make([]rowKey, len(res[0].Rows))
		for i, row := range res[0].Rows {
			if row.Name != names[i] {
				t.Fatalf("row %d name = %q, want request order %q", i, row.Name, names[i])
			}
			out[i] = rowKey{row.Name, string(row.Available.State), string(row.Available.Reason)}
		}
		return out
	}

	noMarker := answer("", "reviewer")
	wantNoMarker := []rowKey{
		{"byOther", "no", "outside-selector"},
		{"byAgent", "yes", ""},
		{"byBoth", "yes", ""},
		{"byMarker", "no", "outside-selector"},
	}
	if !reflect.DeepEqual(noMarker, wantNoMarker) {
		t.Errorf("no marker = %v, want %v", noMarker, wantNoMarker)
	}

	marker := answer("blue", "someone-else")
	wantMarker := []rowKey{
		{"byOther", "yes", ""},
		{"byAgent", "no", "outside-selector"},
		{"byBoth", "yes", ""},
		{"byMarker", "yes", ""},
	}
	if !reflect.DeepEqual(marker, wantMarker) {
		t.Errorf("marker blue = %v, want %v", marker, wantMarker)
	}
}

func TestToolServerCheck_ClassifiesStatus(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		code int
		want fleet.ToolServerJudgement
	}{
		{200, fleet.ToolServerJudgement{State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceAnswered}},
		{204, fleet.ToolServerJudgement{State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceAnswered}},
		{400, fleet.ToolServerJudgement{State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceAnswered}},
		{401, fleet.ToolServerJudgement{State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceAnswered}},
		{403, fleet.ToolServerJudgement{State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceAnswered}},
		{429, fleet.ToolServerJudgement{State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceAnswered}},
		{502, fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerServerUnavailable}},
		{503, fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerServerUnavailable}},
		{504, fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerServerUnavailable}},
		{301, fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerUnclearAnswer}},
		{302, fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerUnclearAnswer}},
		{404, fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerUnclearAnswer}},
		{407, fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerUnclearAnswer}},
		{408, fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerUnclearAnswer}},
		{410, fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerUnclearAnswer}},
		{500, fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerUnclearAnswer}},
		{599, fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerUnclearAnswer}},
	} {
		got := classifyStatus(tc.code, &at)
		if got.State != tc.want.State || got.Reason != tc.want.Reason || got.Evidence != tc.want.Evidence {
			t.Errorf("status %d = %+v, want %+v", tc.code, got, tc.want)
		}
		if got.CheckedAt == nil || !got.CheckedAt.Equal(at) {
			t.Errorf("status %d checkedAt = %v, want the given time", tc.code, got.CheckedAt)
		}
	}
}

type checkTimeoutErr struct{}

func (checkTimeoutErr) Error() string   { return "timed out" }
func (checkTimeoutErr) Timeout() bool   { return true }
func (checkTimeoutErr) Temporary() bool { return true }

func TestToolServerCheck_ClassifiesTransportErrors(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		name string
		err  error
		want fleet.ToolServerJudgement
	}{
		{"context deadline", context.DeadlineExceeded,
			fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerTimedOut}},
		{"net timeout", checkTimeoutErr{},
			fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerTimedOut}},
		{"connect timeout", fmt.Errorf("dial: %w", syscall.ETIMEDOUT),
			fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerTimedOut}},
		{"dns not found", &net.DNSError{Err: "no such host", Name: "no-such.invalid", IsNotFound: true},
			fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerCannotConnect}},
		{"refused", fmt.Errorf("dial: %w", syscall.ECONNREFUSED),
			fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerCannotConnect}},
		{"host unreachable", fmt.Errorf("dial: %w", syscall.EHOSTUNREACH),
			fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerCannotConnect}},
		{"network unreachable", fmt.Errorf("dial: %w", syscall.ENETUNREACH),
			fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerCannotConnect}},
		{"tls", errors.New("tls: failed to verify certificate: x509"),
			fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerUnclearAnswer}},
		{"reset", errors.New("read tcp: connection reset by peer"),
			fleet.ToolServerJudgement{State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerUnclearAnswer}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyTransportError(tc.err, &at)
			if got.State != tc.want.State || got.Reason != tc.want.Reason {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
			if got.CheckedAt == nil || !got.CheckedAt.Equal(at) {
				t.Errorf("checkedAt = %v, want the given time", got.CheckedAt)
			}
			// The judgement is a closed struct and the error, which embeds the
			// address, goes no further.
			if strings.Contains(fmt.Sprintf("%+v", got), tc.err.Error()) {
				t.Errorf("the answer carries the error text: %+v", got)
			}
		})
	}
}

func TestToolServerCheck_TakesNoSandboxMeasurement(t *testing.T) {
	var answer atomic.Value
	var probes atomic.Int32
	answer.Store("the runtime will not start under the policy")
	d, clock := measuredDriver(&answer, &probes)
	d.machine = "test-machine"
	d.runtime = DefaultRuntime
	d.toolServers = checkServers(t, map[string]any{
		"cards": localServerDef(checkProgram(t), nil, nil),
	})

	// Two failed measurements in a row: the second is taken once the first
	// failure's short lifetime has passed.
	if sup, _ := d.sandboxSupportNow(); sup != nil || probes.Load() != 1 {
		t.Fatalf("first read: support=%v probes=%d, want a failed measurement", sup, probes.Load())
	}
	clock.advance(sandbox.MeasuredFailTTL)
	if sup, _ := d.sandboxSupportNow(); sup != nil || probes.Load() != 2 {
		t.Fatalf("after the first lifetime: support=%v probes=%d, want the second failure", sup, probes.Load())
	}
	// Two failures are believed by a read for twice the short lifetime; a create
	// trusts only the short one. At 45 s old the read still trusts the answer and
	// a create would measure again.
	clock.advance(45 * time.Second)
	before := probes.Load()
	if caps := d.Capabilities(); caps.Sandbox != nil || probes.Load() != before {
		t.Fatalf("read inside the backoff: sandbox=%v probes=%d->%d, want unchanged", caps.Sandbox, before, probes.Load())
	}

	withSandbox := reviewerSpec("", "cards")
	withSandbox.Sandbox = &fleet.SandboxSpec{}
	got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{withSandbox})
	if len(got) != 1 || !got[0].Refused {
		t.Fatalf("a sandbox where the kept answer declares none = %+v, want refused", got)
	}
	if probes.Load() != before {
		t.Fatalf("a check with a sandbox measured the runtime: probes=%d, want %d", probes.Load(), before)
	}
	clear := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", "cards")})
	if len(clear) != 1 || clear[0].Refused || len(clear[0].Rows) != 1 || clear[0].Rows[0].Reachable.State != fleet.ToolServerStateYes {
		t.Fatalf("a check without a sandbox = %+v", clear)
	}
	if probes.Load() != before {
		t.Fatalf("a check metered the runtime: probes=%d, want %d", probes.Load(), before)
	}
	// The counter is wired: a create's strict measurement still takes a fresh one.
	if sup, _ := d.sandboxCurrent(context.Background(), true); sup != nil || probes.Load() != before+1 {
		t.Fatalf("strict measurement: support=%v probes=%d->%d, want a fresh failure", sup, before, probes.Load())
	}
}

func TestToolServerCheck_StartsNothing(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	program := filepath.Join(dir, "cards")
	script := "#!/bin/sh\necho ran > " + ran + "\n"
	if runtime.GOOS == "windows" {
		script = "not executed by a check"
	}
	if err := os.WriteFile(program, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := newCheckDriver(t, nil, checkServers(t, map[string]any{
		"cards": localServerDef(program, nil, nil),
	}))
	got := d.CheckToolServers(context.Background(), []fleet.SessionSpec{reviewerSpec("", "cards")})
	if len(got) != 1 || got[0].Refused || len(got[0].Rows) != 1 {
		t.Fatalf("result = %+v", got)
	}
	row := got[0].Rows[0]
	if row.Reachable.State != fleet.ToolServerStateYes || row.Reachable.Evidence != fleet.ToolServerEvidenceProgramFound || row.Reachable.CheckedAt == nil {
		t.Fatalf("local server = %+v, want yes/program-found with a time", row.Reachable)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatalf("the local program ran: stat %v", err)
	}
}
