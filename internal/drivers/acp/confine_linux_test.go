package acp

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sandbox"
)

// The sandbox around a session, on this machine's own kernel, with the stand-in as
// the agent. The real agent under it, with the live suite's probe, is
// e2e/live/internal/acpprobe.

// sandboxRig is a rig whose stand-in can run confined, on a host that can confine.
func sandboxRig(t *testing.T) (*rig, Config) {
	t.Helper()
	if sup, why := sandbox.HostSupport(); sup == nil {
		if os.Getenv("MUSTER_SANDBOX_REQUIRE") == "1" {
			t.Fatalf("this host is required to have the sandbox: %s", why)
		}
		t.Skipf("this host has no sandbox: %s", why)
	}
	r, cfg := sessionRig(t)
	r.into = resolved(t, t.TempDir())
	r.script(script{Into: r.into, Probe: true})
	return r, cfg
}

// confined is a sandboxed create in cwd that lets the stand-in read its script and
// write what it saw.
func (r *rig) confined(cwd string) fleet.SessionSpec {
	s := in(cwd)
	s.Sandbox = &fleet.SandboxSpec{ReadPaths: []fleet.AbsolutePath{fleet.AbsolutePath(r.agent)},
		WritePaths: []fleet.AbsolutePath{fleet.AbsolutePath(r.into)}}
	return s
}

func paths(in []fleet.AbsolutePath) (out []string) {
	for _, p := range in {
		out = append(out, string(p))
	}
	return out
}

func TestSandbox_ASessionIsConfinedAndStaysSo(t *testing.T) {
	r, cfg := sandboxRig(t)
	d := open(t, cfg)
	caps := d.Capabilities()
	if caps.Sandbox == nil || caps.SandboxUnavailable != "" || !slices.Equal(caps.Sandbox.Network, []fleet.SandboxNetwork{fleet.SandboxNetworkOpen}) ||
		len(caps.Sandbox.PackageCache) != 0 {
		t.Fatalf("declared %+v (%q)", caps.Sandbox, caps.SandboxUnavailable)
	}

	// The control: without a sandbox the agent gets at all three, so the check can
	// be seen to work.
	free := mustCreate(t, d, in(t.TempDir()))
	if got := r.starts()[0].Reached; free.State.Sandbox != nil || !slices.Equal(got, []string{"guard", "journal", "socket"}) {
		t.Fatalf("unconfined: state %+v, reached %v", free.State.Sandbox, got)
	}
	mustClose(t, d, free)

	cwd := resolved(t, t.TempDir())
	s := mustCreate(t, d, r.confined(cwd))
	start := r.starts()[1]
	if len(start.Reached) != 0 {
		t.Errorf("from inside the sandbox the agent reached %v", start.Reached)
	}
	sb := s.State.Sandbox
	if sb == nil || sb.Network != fleet.SandboxNetworkOpen || sb.Mechanism != caps.Sandbox.Mechanism {
		t.Fatalf("the state says %+v", sb)
	}
	dir := d.sessionDir(d.find(s.ID).key)
	wantWrite := []string{cwd, r.into, filepath.Join(dir, homeName), filepath.Join(dir, receiptName)}
	slices.Sort(wantWrite)
	if !slices.Equal(paths(sb.WritePaths), wantWrite) {
		t.Errorf("writable %v, want %v", paths(sb.WritePaths), wantWrite)
	}
	// Of the state directory it reads its guard's copy besides, and no more.
	for _, p := range paths(sb.ReadPaths) {
		if strings.HasPrefix(p, r.state) && p != filepath.Join(dir, guardName) && !slices.Contains(wantWrite, p) {
			t.Errorf("it may read %s", p)
		}
	}
	if got := sessions(t, d); len(got) != 1 || got[0].State.Sandbox == nil {
		t.Errorf("the list has %+v", got)
	}
	var rec record
	if _, err := d.records.Load(d.find(s.ID).key, &rec); err != nil || rec.Version != confinedRecordVersion || rec.Start.Sandbox == nil {
		t.Errorf("the record is %+v (%v)", rec, err)
	}

	// A turn works, and an agent that is started again is confined again.
	mustQueue(t, d, s, "one")
	waitStatus(t, d, s, fleet.StatusIdle)
	kill(t, d, s)
	st := r.restarted(d, s, 3)
	if got := r.starts()[2].Reached; st.Sandbox == nil || len(got) != 0 {
		t.Errorf("started again: state %+v, reached %v", st.Sandbox, got)
	}

	// So is one a restart of the service takes over.
	must(t, d.Shutdown())
	d = open(t, cfg)
	if st := waitStatus(t, d, s, fleet.StatusIdle); st.Sandbox == nil {
		t.Errorf("after a restart of the service the state is %+v", st)
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// A switch of model and effort (muster #936) rewrites what the record starts the
// agent with: the sandbox stays in it, and the next starts are confined.
func TestSandbox_ASwitchedSessionStaysConfined(t *testing.T) {
	r, cfg := sandboxRig(t)
	cfg.limits.probe, cfg.limits.probeAge = []time.Duration{time.Hour}, time.Hour
	r.script(script{Into: r.into, Probe: true, Levels: map[string][]string{"a/two": lowHigh}})
	d := open(t, cfg)
	waitModels(t, d)
	s := mustCreate(t, d, r.confined(resolved(t, t.TempDir())))
	confirmed(t, s, switchModel(t, d, s, "a/two"))
	confirmed(t, s, switchEffort(t, d, s, "high"))
	var rec record
	if _, err := d.records.Load(d.find(s.ID).key, &rec); err != nil || rec.Version != confinedRecordVersion || rec.Start.Sandbox == nil {
		t.Fatalf("after the switches the record is %+v (%v)", rec, err)
	}

	for _, again := range []string{"the agent ended", "the service restarted and the agent ended"} {
		if again != "the agent ended" {
			must(t, d.Shutdown())
			d = open(t, cfg)
			waitStatus(t, d, s, fleet.StatusIdle)
			waitModels(t, d)
		}
		starts, before := len(r.starts()), len(r.got())
		kill(t, d, s)
		st := r.restarted(d, s, starts+1)
		if got := r.starts()[starts].Reached; st.Sandbox == nil || len(got) != 0 {
			t.Errorf("%s: state %+v, reached %v", again, st.Sandbox, got)
		}
		if got := r.set(before); !slices.Equal(got, []string{"model a/two", "effort high"}) {
			t.Errorf("%s: it was asked %v", again, got)
		}
	}
	mustClose(t, d, s)
}

// The create's folders are judged before anything of the session exists.
func TestSandbox_Refused(t *testing.T) {
	r, cfg := sandboxRig(t)
	home := resolved(t, t.TempDir())
	t.Setenv("HOME", filepath.Join(home, "me"))
	must(t, os.MkdirAll(filepath.Join(home, "me"), 0o700))
	service := resolved(t, t.TempDir())
	must(t, os.WriteFile(filepath.Join(service, "config.json"), nil, 0o600))
	cfg.ServiceFiles = []string{filepath.Join(service, "config.json")}
	cfg.Path = []string{resolved(t, t.TempDir())}
	d := open(t, cfg)

	abs := func(p ...string) []fleet.AbsolutePath {
		out := make([]fleet.AbsolutePath, len(p))
		for i := range p {
			out[i] = fleet.AbsolutePath(p[i])
		}
		return out
	}
	for name, c := range map[string]struct {
		change func(*fleet.SessionSpec)
		kind   fleet.ErrorKind
		says   string
	}{
		"a closed network": {func(s *fleet.SessionSpec) { s.Sandbox.Network = fleet.SandboxNetworkClosed }, fleet.ErrorUnsupported, "loopback"},
		"a package cache": {func(s *fleet.SessionSpec) {
			s.Sandbox.PackageCache = &fleet.SandboxPackageCache{Path: fleet.AbsolutePath(r.own)}
		}, fleet.ErrorUnsupported, "packageCache"},
		"cwd holds the guard and the home": {func(s *fleet.SessionSpec) { s.Cwd = fleet.AbsolutePath(r.state) }, fleet.ErrorInvalid, "state directory"},
		"a write that holds them":          {func(s *fleet.SessionSpec) { s.Sandbox.WritePaths = abs(r.state) }, fleet.ErrorInvalid, "state directory"},
		"a write inside them":              {func(s *fleet.SessionSpec) { s.Sandbox.WritePaths = abs(filepath.Join(r.state, folderName)) }, fleet.ErrorInvalid, "state directory"},
		"a read of them":                   {func(s *fleet.SessionSpec) { s.Sandbox.ReadPaths = abs(r.state) }, fleet.ErrorInvalid, "state directory"},
		"cwd holds the operator's guard":   {func(s *fleet.SessionSpec) { s.Cwd = fleet.AbsolutePath(r.own) }, fleet.ErrorInvalid, "its own guard"},
		"a write of the operator's guard":  {func(s *fleet.SessionSpec) { s.Sandbox.WritePaths = abs(r.own) }, fleet.ErrorInvalid, "its own guard"},
		"cwd holds the user's home":        {func(s *fleet.SessionSpec) { s.Cwd = fleet.AbsolutePath(home) }, fleet.ErrorInvalid, "home directory"},
		"a read of the user's home":        {func(s *fleet.SessionSpec) { s.Sandbox.ReadPaths = abs(filepath.Join(home, "me")) }, fleet.ErrorInvalid, "home directory"},
		"a write of the agent":             {func(s *fleet.SessionSpec) { s.Sandbox.WritePaths = abs(r.agent) }, fleet.ErrorInvalid, "agent's install"},
		"a write of the PATH":              {func(s *fleet.SessionSpec) { s.Sandbox.WritePaths = abs(cfg.Path[0]) }, fleet.ErrorInvalid, "agent's install"},
		"the service's configuration":      {func(s *fleet.SessionSpec) { s.Sandbox.ReadPaths = abs(service) }, fleet.ErrorInvalid, "configuration or binary"},
		"a folder that is not there":       {func(s *fleet.SessionSpec) { s.Sandbox.WritePaths = abs(filepath.Join(r.into, "gone")) }, fleet.ErrorInvalid, "gone"},
		"a relative folder":                {func(s *fleet.SessionSpec) { s.Sandbox.ReadPaths = abs("work") }, fleet.ErrorInvalid, "absolute"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := r.confined(resolved(t, t.TempDir()))
			c.change(&spec)
			_, err := create(d, spec)
			if kind, retryable := kindOf(err); kind != c.kind || retryable || !strings.Contains(err.Error(), c.says) {
				t.Errorf("answered %v (%s), want %s naming %q", err, kind, c.kind, c.says)
			}
			r.nothingLeft(d, "the refusal")
		})
	}
}

// A folder the session could write, with a link put in its place, would choose its
// own grants at the next start.
func TestSandbox_ASwappedFolderIsNotGranted(t *testing.T) {
	r, cfg := sandboxRig(t)
	d := open(t, cfg)
	work := resolved(t, t.TempDir())
	granted := filepath.Join(work, "granted")
	must(t, os.Mkdir(granted, 0o700))
	spec := r.confined(resolved(t, t.TempDir()))
	spec.Sandbox.WritePaths = append(spec.Sandbox.WritePaths, fleet.AbsolutePath(granted))
	s := mustCreate(t, d, spec)
	// As a session has to have a conversation to be taken up again.
	mustQueue(t, d, s, "one")
	waitStatus(t, d, s, fleet.StatusIdle)

	must(t, os.Remove(granted))
	must(t, os.Symlink(resolved(t, t.TempDir()), granted))
	kill(t, d, s)
	st := waitStatus(t, d, s, fleet.StatusDead)
	if !strings.Contains(st.Evidence, "leads somewhere else") {
		t.Errorf("the session reads %q", st.Evidence)
	}
	if len(r.starts()) != 1 {
		t.Errorf("the agent started %d times", len(r.starts()))
	}
	mustClose(t, d, s)
}

// An agent that does not start inside the sandbox has the capability withheld,
// with the reason, and runs without one as before.
func TestSandbox_AnAgentThatDoesNotStartInside(t *testing.T) {
	r, cfg := sandboxRig(t)
	outside := filepath.Join(resolved(t, t.TempDir()), "needed")
	must(t, os.WriteFile(outside, nil, 0o600))
	wrapper := filepath.Join(resolved(t, t.TempDir()), "agent")
	must(t, os.WriteFile(wrapper, []byte("#!/bin/sh\ncat "+outside+" || exit 3\necho 1.19.6\n"), 0o700))
	cfg.Binary = wrapper
	d := open(t, cfg)
	caps := d.Capabilities()
	if caps.Sandbox != nil || !strings.HasPrefix(caps.SandboxUnavailable, notUnderSandbox) {
		t.Fatalf("declared %+v (%q)", caps.Sandbox, caps.SandboxUnavailable)
	}
	_, err := create(d, r.confined(t.TempDir()))
	if kind, _ := kindOf(err); kind != fleet.ErrorUnsupported || !strings.Contains(err.Error(), "did not start under the sandbox") {
		t.Errorf("answered %v", err)
	}
	r.nothingLeft(d, "the refusal")
}

func TestSandbox_AHostWithoutOne(t *testing.T) {
	r, cfg := sessionRig(t)
	cfg.host = func() (*fleet.SandboxSupport, string) { return nil, "no mechanism here" }
	d := open(t, cfg)
	if caps := d.Capabilities(); caps.Sandbox != nil || caps.SandboxUnavailable != "no mechanism here" {
		t.Errorf("declared %+v (%q)", caps.Sandbox, caps.SandboxUnavailable)
	}
	spec := in(t.TempDir())
	spec.Sandbox = &fleet.SandboxSpec{}
	_, err := create(d, spec)
	if kind, _ := kindOf(err); kind != fleet.ErrorUnsupported || !strings.Contains(err.Error(), "no mechanism here") {
		t.Errorf("answered %v", err)
	}
	r.nothingLeft(d, "the refusal")
	mustClose(t, d, mustCreate(t, d, in(t.TempDir())))
}
