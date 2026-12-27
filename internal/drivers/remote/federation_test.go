package remote

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
	tmuxdrv "github.com/futurelastic/muster/internal/drivers/tmux"
	"github.com/futurelastic/muster/internal/service"
)

// These tests assemble the whole federation path in one process:
//
//	caller -> Service A -> remote.Driver -> HTTP -> Service B -> real driver
//
// Service A holds no local driver and one peer. Service B holds a real
// driver and answers for itself. Neither service is modified for the
// occasion, and A never learns that its peer is remote — it registers a
// driver.Driver and calls it.
//
// That is §4.2's claim stated as an executable assertion: "cross-machine
// operation is not a feature layered on top of the abstraction — it is one
// implementation of it." If the interface could not express a session on
// another machine, this file would not compile, or it would need a special
// case somewhere. It needs neither.
//
// One machine is enough to test this. Two machines would additionally test
// the network; they would not test the design any harder.

// peerService builds Service B: a real service, serving a real driver over
// a real HTTP surface.
// allowMutations must be set explicitly by any test that exercises a
// mutating verb: the service refuses them by default (§6 requirement 3).
// Without it, a mutation is refused as "unauthorized" — the same wire kind a
// genuine authority failure produces, which would make a test asserting on
// authority propagation pass or fail for the wrong reason.
func peerService(t *testing.T, self fleet.MachineId, runtime fleet.RuntimeId, d driver.Driver, token string, allowMutations bool) string {
	t.Helper()
	svcB := service.New(self)
	if err := svcB.RegisterLocalDriver(runtime, d); err != nil {
		t.Fatalf("registering driver on the peer: %v", err)
	}
	srv := httptest.NewServer(service.NewMux(svcB, service.Config{
		Token: token, AllowLocalMutations: allowMutations,
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// homeService builds Service A: no local drivers, one peer reached through
// the remote driver.
func homeService(t *testing.T, self fleet.MachineId, peer fleet.MachineId, rd *Driver) *service.Service {
	t.Helper()
	svcA := service.New(self)
	if err := svcA.RegisterPeerDriver(peer, rd); err != nil {
		t.Fatalf("registering the remote driver as a peer: %v", err)
	}
	return svcA
}

// The structural claim, with a driver that supports nothing: a peer's
// "unsupported" must arrive as unsupported, not as an empty result and not
// as a generic failure. This runs everywhere, including CI.
func TestFederatedUnsupportedSurvivesTheWholePath(t *testing.T) {
	const token = "federation-token"
	base := peerService(t, "peerbox", "stub", &stub.Driver{}, token, false)

	rd := New("peerbox", base, WithDeadline(2*time.Second))
	svcA := homeService(t, "homebox", "peerbox", rd)

	got, err := svcA.ListSessions(context.Background(), fleetCaller(token), service.ScopeFleet,
		driver.ListFilter{}, 0)
	if err != nil {
		t.Fatalf("fleet-scoped list failed outright: %v", err)
	}

	// §5.7 at the top of the whole stack: the peer answered, and said it
	// cannot do this. That is not an empty fleet.
	if got.Complete() {
		t.Error("a peer that cannot answer must not produce a complete envelope")
	}
	var sawPeer bool
	for _, src := range got.Sources() {
		if src.Machine == "peerbox" {
			sawPeer = true
			if src.Status == fleet.SourceOK {
				t.Errorf("peer reported ok despite its driver supporting nothing")
			}
			if src.Error == "" {
				t.Error("peer source carries no explanation")
			}
		}
	}
	if !sawPeer {
		t.Fatalf("the peer contributed no SourceStatus at all; sources=%+v", got.Sources())
	}
}

// The authority rule, end to end and through a real HTTP surface.
func TestFederatedMutationCarriesTheOriginalCallersAuthority(t *testing.T) {
	const token = "federation-token"
	base := peerService(t, "peerbox", "stub", &stub.Driver{}, token, true) // exercises a mutating verb
	rd := New("peerbox", base)

	// No authority: refused before a request is ever made. There is no
	// proxy credential to fall back to — that is the point of the fix.
	_, err := rd.Send(context.Background(), fleet.Request{Caller: fleet.Caller{Principal: "addr:test"}},
		fleet.SessionRef{Machine: "peerbox", ID: "x"}, "hello", driver.SendOptions{})
	if !errors.Is(err, ErrNoCallerAuthority) {
		t.Fatalf("want ErrNoCallerAuthority, got %v", err)
	}

	// With the caller's own credential, the request reaches the peer's
	// driver and gets that driver's honest answer rather than an auth
	// failure.
	_, err = rd.Send(context.Background(), fleetCaller(token),
		fleet.SessionRef{Machine: "peerbox", ID: "x"}, "hello", driver.SendOptions{})
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("want a typed wire error, got %v", err)
	}
	if fe.Kind == fleet.ErrorUnauthorized {
		t.Errorf("the caller's credential was rejected; authority did not survive proxying")
	}
	if fe.Kind != fleet.ErrorUnsupported {
		t.Logf("note: peer answered %q (%s)", fe.Kind, fe.Message)
	}
}

// fleetCaller is what a service derives from an inbound request: the
// principal that asked, and the credential they presented.
func fleetCaller(tok string) fleet.Request {
	return fleet.Request{Caller: fleet.Caller{Principal: "addr:test", Credential: tok}}
}

// A peer that is down must degrade the fleet view, never fail it, and never
// vanish from it (§5.7, §4.4).
func TestFederatedUnreachablePeerDegradesRatherThanFails(t *testing.T) {
	const token = "federation-token"
	rd := New("peerbox", "http://127.0.0.1:1", WithDeadline(300*time.Millisecond))
	svcA := homeService(t, "homebox", "peerbox", rd)

	started := time.Now()
	got, err := svcA.ListSessions(context.Background(), fleetCaller(token), service.ScopeFleet, driver.ListFilter{}, 0)
	elapsed := time.Since(started)

	if err != nil {
		t.Fatalf("one dead peer must not fail a fleet-wide query: %v", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("took %s to give up on an unreachable peer", elapsed)
	}
	if got.Complete() {
		t.Error("envelope reported complete with a dead peer in it")
	}
	var found bool
	for _, src := range got.Sources() {
		if src.Machine == "peerbox" {
			found = true
			if src.Status == fleet.SourceOK {
				t.Error("a dead peer reported ok")
			}
		}
	}
	if !found {
		t.Error("the dead peer vanished from sources instead of appearing as unreachable")
	}
}

// privateMux is a multiplexer of this test's own, made as the terminal driver's
// tests make one (newServerRig there): a socket directory nobody else uses,
// reached through a wrapper that clears the environment, so that not even $TMUX
// leads back to the machine's own server (muster #861). The wrapper is the
// binary the driver is given, and server is the name its sessions run on.
func privateMux(t *testing.T) (wrapper, server string) {
	t.Helper()
	if os.Getenv("FLEET_TMUX_INTEGRATION") != "1" {
		t.Skip("set FLEET_TMUX_INTEGRATION=1 to run against a real multiplexer")
	}
	bin := os.Getenv("FLEET_TMUX_BIN")
	if bin == "" {
		var err error
		if bin, err = exec.LookPath("tmux"); err != nil {
			t.Skip("no multiplexer on PATH")
		}
	}
	// Under /tmp, not the test's directory: a unix socket path has a short cap.
	dir, err := os.MkdirTemp("/tmp", "fl-srv-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	wrapper = filepath.Join(t.TempDir(), "mux")
	script := "#!/bin/sh\nexec env -i HOME=" + quote(os.Getenv("HOME")) + " PATH=" + quote(os.Getenv("PATH")) +
		" LANG=C.UTF-8 TMUX_TMPDIR=" + quote(dir) + " " + quote(bin) + " \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	server = "muster-t" + strings.TrimPrefix(filepath.Base(dir), "fl-srv-")
	// Registered after the directory's removal, so it runs before it.
	t.Cleanup(func() { _ = exec.Command(wrapper, "-L", server, "kill-server").Run() })
	return wrapper, server
}

// The one that matters: a real driver, over a real HTTP surface, seen
// through the remote driver, carrying real sessions.
//
// Read-only through the service. The sessions are this test's own.
func TestFederatedListOfRealSessionsThroughARemoteDriver(t *testing.T) {
	wrapper, server := privateMux(t)
	cwd := map[string]string{}
	for _, name := range []string{"fed-a", "fed-b"} {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(wrapper, "-L", server, "new-session", "-d", "-x", "80", "-y", "24",
			"-s", name, "-c", dir, "exec cat").CombinedOutput(); err != nil {
			t.Fatalf("starting session %q on the private server: %v %s", name, err, out)
		}
		cwd[name] = dir
	}

	const token = "federation-token"
	local := tmuxdrv.New("peerbox", tmuxdrv.WithBinary(wrapper), tmuxdrv.WithServer(server))
	base := peerService(t, "peerbox", tmuxdrv.DefaultRuntime, local, token, false) // read-only

	rd := New("peerbox", base, WithDeadline(10*time.Second))
	svcA := homeService(t, "homebox", "peerbox", rd)

	// What the driver sees directly, on the machine it runs on.
	direct, err := local.List(context.Background(), fleetCaller(token), driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(direct.Items()) != len(cwd) {
		t.Fatalf("the driver lists %d sessions, want the %d this test made", len(direct.Items()), len(cwd))
	}

	// What a caller sees through service -> remote driver -> HTTP -> service.
	viaFleet, err := svcA.ListSessions(context.Background(), fleetCaller(token), service.ScopeFleet,
		driver.ListFilter{}, 0)
	if err != nil {
		t.Fatalf("federated list failed: %v", err)
	}

	// Nothing but this test touches these sessions, so the two reads agree.
	if len(viaFleet.Items()) != len(cwd) {
		t.Fatalf("the federated view holds %d sessions, want %d: %+v", len(viaFleet.Items()), len(cwd), viaFleet.Items())
	}

	// Statuses must survive the round trip intact — including the
	// confidence, which is the field §5.6 exists to protect. A federation
	// layer that upgraded "inferred" to "observed" in transit would destroy
	// the exact distinction the design is built around.
	byID := map[string]fleet.Session{}
	for _, s := range direct.Items() {
		byID[s.ID] = s
	}
	for _, s := range viaFleet.Items() {
		want, ok := byID[s.ID]
		if !ok {
			t.Errorf("federation returned session %q, which the peer does not list, or returned it twice", s.ID)
			continue
		}
		delete(byID, s.ID)
		if s.State.Confidence != fleet.ConfidenceInferred {
			t.Errorf("session %q came back as %q through federation; the peer "+
				"reported inferred (§5.6)", s.ID, s.State.Confidence)
		}
		if s.State.Status != want.State.Status {
			t.Errorf("session %q: status %q through federation, %q directly", s.ID, s.State.Status, want.State.Status)
		}
		if string(s.Cwd) != cwd[s.ID] || s.Cwd != want.Cwd {
			t.Errorf("session %q: cwd %q through federation, %q directly, started in %q", s.ID, s.Cwd, want.Cwd, cwd[s.ID])
		}
		if s.State.Evidence == "" {
			t.Errorf("session %q lost its evidence in transit (§2.3)", s.ID)
		}
		if s.Machine != "peerbox" {
			t.Errorf("session %q reports machine %q, want peerbox", s.ID, s.Machine)
		}
	}

	// And the peer's own SourceStatus was adopted, not manufactured.
	var peerSrc *fleet.SourceStatus
	for i := range viaFleet.Sources() {
		if viaFleet.Sources()[i].Machine == "peerbox" {
			peerSrc = &viaFleet.Sources()[i]
		}
	}
	if peerSrc == nil {
		t.Fatalf("peer contributed no source; got %+v", viaFleet.Sources())
	}
	if peerSrc.Count == nil || *peerSrc.Count != len(cwd) {
		t.Errorf("the peer's own count was not adopted (§13.2): %+v", *peerSrc)
	}
}

// muster #174, end to end: on a fleet read the budget that fires is the
// caller's own Fleet-Deadline-Ms whenever it is shorter than this driver's
// bound, and the requesting daemon's log now says so — budget and bound side
// by side — instead of recording nothing while consumers count the misses.
func TestFederatedPeerMissIsLoggedWithTheCallersBudget(t *testing.T) {
	const token = "federation-token"
	buf := captureLog(t)
	srv := hungPeer(t)
	rd := New("fedmissbox", srv.URL, WithDeadline(5*time.Second))
	svcA := homeService(t, "homebox", "fedmissbox", rd)

	got, err := svcA.ListSessions(context.Background(), fleetCaller(token), service.ScopeFleet,
		driver.ListFilter{}, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("one slow peer must not fail a fleet-wide query: %v", err)
	}
	if got.Complete() {
		t.Error("a peer that missed its deadline must leave the envelope incomplete")
	}

	lines := missLines(buf, "fedmissbox")
	if len(lines) != 1 {
		t.Fatalf("want exactly one miss line, got:\n%s", buf.String())
	}
	if budget := mustDur(t, lines[0][4]); budget < 150*time.Millisecond || budget > 250*time.Millisecond {
		t.Errorf("budget = %s, want the caller's ~200ms", budget)
	}
	if lines[0][5] != "5s" {
		t.Errorf("bound = %q, want the driver's own 5s — the caller shortened it", lines[0][5])
	}
	if lines[0][7] != "deadline" {
		t.Errorf("kind = %q", lines[0][7])
	}
}
