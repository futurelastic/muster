package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// muster #1025: every runtime of this service names the engine (agent program)
// it runs on its GET /v1/runtimes row, and a peer's row is passed on exactly as
// the peer sent it — an absent engine stays absent, never filled in.

// engineDriver is a local driver that names its engine.
type engineDriver struct {
	stub.Driver
	engine fleet.EngineId
}

func (e *engineDriver) Engine() fleet.EngineId { return e.engine }

var _ driver.EngineReporter = (*engineDriver)(nil)

// engineRefusalDriver is a registered driver that is down for a version reason,
// so the unavailable registered row is exercised too.
type engineRefusalDriver struct {
	engineDriver
}

func (d *engineRefusalDriver) RuntimeRefusal(context.Context) (fleet.UnavailableCause, string, bool) {
	return fleet.CauseUnsupportedVersion, "the runtime is older than this service supports", true
}

func TestListRuntimes_EveryLocalRowNamesTheEngineItsDriverReports(t *testing.T) {
	svc := New("test-machine")
	if err := svc.RegisterLocalDriver("rt-engine",
		&engineDriver{Driver: stub.Driver{DeadlineMs: 200}, engine: "claude-code"}); err != nil {
		t.Fatal(err)
	}
	// A registered driver that is down still names its engine.
	if err := svc.RegisterLocalDriver("rt-down",
		&engineRefusalDriver{engineDriver{Driver: stub.Driver{DeadlineMs: 200}, engine: "codex"}}); err != nil {
		t.Fatal(err)
	}
	// A driver with no reporter leaves the row without one: "nobody said",
	// never a made-up name.
	if err := svc.RegisterLocalDriver("rt-silent", &idDriver{Driver: stub.Driver{DeadlineMs: 200}}); err != nil {
		t.Fatal(err)
	}
	// An enabled runtime with no working driver still names the engine it
	// would run, from what its registration stated.
	b := &lateBuild{}
	b.set(nil, &driver.UnavailableError{Cause: fleet.CauseNotInstalled, Err: errors.New("not found")})
	o := optional(b)
	o.Engine = "opencode"
	stop := svc.StartOptionalRuntime(context.Background(), o)
	defer stop()

	rows := runtimeRows(t, svc)
	up, _ := findRow(rows, "rt-engine")
	if up.Engine != "claude-code" {
		t.Errorf("rt-engine engine = %q, want the driver's own", up.Engine)
	}
	down, _ := findRow(rows, "rt-down")
	if down.Status != fleet.RuntimeUnavailable || down.Engine != "codex" {
		t.Errorf("rt-down = %+v, want an unavailable row that still names its engine", down)
	}
	silent, _ := findRow(rows, "rt-silent")
	if silent.Engine != "" {
		t.Errorf("rt-silent engine = %q, want none — the driver never said", silent.Engine)
	}
	late, _ := findRow(rows, "rt-late")
	if late.Status != fleet.RuntimeUnavailable || late.Engine != "opencode" {
		t.Errorf("rt-late = %+v, want an unavailable row naming the engine its registration stated", late)
	}
}

func TestListRuntimes_APeersEngineIsPassedThroughEvenWhenAbsent(t *testing.T) {
	svc := New("testbox")
	peer := func(rt fleet.RuntimeId, engine fleet.EngineId) driver.PeerRuntime {
		return driver.PeerRuntime{
			Runtime:      rt,
			Capabilities: fleet.DriverCapabilities{DeadlineMs: 5000, Source: fleet.CapabilitiesObserved},
			Models:       fleet.NoModels(),
			Engine:       engine,
		}
	}
	if err := svc.RegisterPeerDriver("peerbox", &peerTableDriver{
		peerCapsDriver: peerCapsDriver{
			caps:    fleet.DriverCapabilities{DeadlineMs: 5000, Source: fleet.CapabilitiesObserved},
			runtime: "claude-code-tmux",
		},
		rows: []driver.PeerRuntime{peer("claude-code-tmux", "claude-code"), peer("opencode", "")},
	}); err != nil {
		t.Fatal(err)
	}

	rows := runtimeRows(t, svc)
	cc, _ := findRow(rows, "claude-code-tmux")
	if cc.Engine != "claude-code" {
		t.Errorf("the peer's named engine = %q, want it passed through", cc.Engine)
	}
	oc, _ := findRow(rows, "opencode")
	if oc.Engine != "" {
		t.Errorf("a peer row that named no engine = %q, want absent — never invented", oc.Engine)
	}
}

// The wire form: `engine` is a string when the runtime names one and absent
// when it does not, so an older peer's row and one from a driver that cannot
// say are both passed on without a value.
func TestRuntimesWire_EngineIsAStringOrAbsent(t *testing.T) {
	svc := New("test-machine")
	if err := svc.RegisterLocalDriver("rt-engine",
		&engineDriver{Driver: stub.Driver{DeadlineMs: 200}, engine: "claude-code"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterLocalDriver("rt-silent", &idDriver{Driver: stub.Driver{DeadlineMs: 200}}); err != nil {
		t.Fatal(err)
	}
	srv := newServer(svc, t)
	req := authedRequest(t, http.MethodGet, srv.URL+"/v1/runtimes", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Items []struct {
			Runtime fleet.RuntimeId  `json:"runtime"`
			Engine  *json.RawMessage `json:"engine"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	got := map[fleet.RuntimeId]string{}
	absent := map[fleet.RuntimeId]bool{}
	for _, it := range body.Items {
		if it.Engine == nil {
			absent[it.Runtime] = true
			continue
		}
		got[it.Runtime] = string(*it.Engine)
	}
	if got["rt-engine"] != `"claude-code"` {
		t.Errorf("rt-engine engine = %q, want the JSON string \"claude-code\"", got["rt-engine"])
	}
	if !absent["rt-silent"] {
		t.Errorf("rt-silent row = %+v, want no engine key at all", got["rt-silent"])
	}
}
