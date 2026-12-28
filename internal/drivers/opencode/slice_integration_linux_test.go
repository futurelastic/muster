//go:build linux

package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionslice"
	"github.com/futurelastic/muster/internal/sessionslice/slicetest"
)

// muster #706, against this host's own user systemd manager
// (FLEET_SLICE_INTEGRATION=1). The runtime is the stand-in this test binary is;
// the scopes, the slice and the kernel's memory kills are real.

// shIn runs a command as a tool of the session would be run: by the runtime.
func shIn(t *testing.T, srv *server, command string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"cmd": command})
	req, _ := http.NewRequest(http.MethodPost, srv.baseURL+"/__test/sh", bytes.NewReader(body))
	req.SetBasicAuth(srv.username, srv.password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("running a tool in the session: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Out string `json:"out"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Out
}

// zeros is an endless run of zero bytes.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// scopeOf is the unit name of the scope pid runs in.
func scopeOf(t *testing.T, pid int) string {
	t.Helper()
	group := slicetest.GroupOf(t, strconv.Itoa(pid))
	return group[strings.LastIndexByte(group, '/')+1:]
}

func limitScope(t *testing.T, scope, max string) {
	t.Helper()
	out, err := exec.Command("systemctl", "--user", "set-property", "--runtime", scope, "MemoryMax="+max, "MemorySwapMax=0").CombinedOutput()
	if err != nil {
		t.Fatalf("limiting %s: %v: %s", scope, err, out)
	}
}

func TestRealSlice_TheRuntimeAndWhatItStartsAreInTheSliceAndARestartAdoptsIt(t *testing.T) {
	name := slicetest.Real(t)
	launcher := sessionslice.New(name, sessionslice.WithLogf(t.Logf))
	state := t.TempDir()
	d1, _ := adoptDriver(t, state, WithSessionSlice(launcher))
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "placed"})
	known, _ := d1.wasSeen(sess.ID)
	pid := known.srv.proc.pid()
	leakGuard(t, pid)

	in := "/" + name + "/"
	own := slicetest.GroupOf(t, "self")
	t.Logf("this process: %s", own)
	group := slicetest.GroupOf(t, strconv.Itoa(pid))
	t.Logf("the runtime:  %s", group)
	if !strings.Contains(group, in) {
		t.Fatalf("the runtime is not in the slice")
	}
	// A CPU-heavy process a tool starts later, as a build is.
	heavy := shIn(t, known.srv, `sh -c 'while :; do :; done' >/dev/null 2>&1 & p=$!; sleep 0.3; cat /proc/$p/cgroup; kill $p`)
	t.Logf("its busy child: %s", slicetest.Group(heavy))
	if !strings.Contains(slicetest.Group(heavy), in) {
		t.Fatalf("a process the session started is not in the slice: %q", heavy)
	}

	_ = d1.Shutdown()
	d2, _ := adoptDriver(t, state, WithSessionSlice(launcher))
	t.Cleanup(func() { _ = d2.Shutdown() })
	again, ok := d2.wasSeen(sess.ID)
	if !ok || again.srv == nil || again.srv.proc.pid() != pid {
		t.Fatalf("after the restart the runtime %d was not adopted", pid)
	}
	if got := slicetest.GroupOf(t, strconv.Itoa(pid)); got != group {
		t.Fatalf("the adopted runtime moved: %s", got)
	}
	t.Logf("adopted pid %d, still in the slice", pid)
	if _, err := d2.Close(t.Context(), testReq, sess.SessionRef); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitGone(t, "the runtime", pid)
}

func TestRealSlice_AnOOMKillOfTheRuntimeIsAStopForMemory(t *testing.T) {
	name := slicetest.Real(t)
	state := t.TempDir()
	sink := &parkLog{}
	d := newStateDriver(t, state, WithLogf(sink.logf), WithSessionSlice(sessionslice.New(name)))
	t.Cleanup(func() { _ = d.Shutdown() })
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Name: "victim"})
	known, _ := d.wasSeen(sess.ID)
	srv := known.srv

	limitScope(t, scopeOf(t, srv.proc.pid()), "200M")
	// The runtime itself has to be what grows: a limit lowered under what it
	// already holds kills nothing until it next allocates. It reads this whole
	// body into memory.
	go func() {
		req, _ := http.NewRequest(http.MethodPost, srv.baseURL+"/__test/log", io.LimitReader(zeros{}, 600<<20))
		req.SetBasicAuth(srv.username, srv.password)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	waitPhase(t, d, srv, phaseParked)
	st := parkState(t, d, sess.SessionRef)
	t.Logf("evidence: %s", st.Evidence)
	if !strings.Contains(st.Evidence, "killed the session's runtime process for memory") {
		t.Fatalf("an OOM kill inside a scope read as something else: %q", st.Evidence)
	}
	if rec := parkedRecordOf(t, state, sess.ID); rec.Parked == nil || rec.Parked.Cause != causeOOMKill {
		t.Fatalf("record Parked = %+v, want oom-kill", rec.Parked)
	}
}

func TestRealSlice_AnOOMKillOfAToolLeavesTheRuntimeUp(t *testing.T) {
	name := slicetest.Real(t)
	d := newStateDriver(t, t.TempDir(), WithSessionSlice(sessionslice.New(name)))
	t.Cleanup(func() { _ = d.Shutdown() })
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Name: "survivor"})
	known, _ := d.wasSeen(sess.ID)
	srv := known.srv
	pid := srv.proc.pid()

	limitScope(t, scopeOf(t, pid), "200M")
	// tail keeps what it has read until a newline comes, which /dev/zero never
	// sends.
	out := shIn(t, srv, `head -c 600000000 /dev/zero | tail; echo "tool status $?"`)
	t.Logf("the tool: %s", strings.TrimSpace(out))
	dir, _ := oomCountDir(pid)
	n, ok := readOOMKills(dir)
	t.Logf("oom_kill in %s: %d (%v)", dir, n, ok)
	if !ok || n == 0 {
		t.Fatalf("the kernel killed nothing, so this measured nothing")
	}
	time.Sleep(time.Second) // the scope's policy has had its chance to act
	if srv.proc.exited() || d.phaseOf(srv) != phaseRunning {
		t.Fatalf("one tool's OOM kill ended the runtime (phase %d)", d.phaseOf(srv))
	}
	if _, err := os.Stat("/proc/" + strconv.Itoa(pid)); err != nil {
		t.Fatal("the runtime is gone")
	}
}

// muster #770 point 4, against this host's own user manager and the REAL 2.6.6:
// a tool server that ignores its closed input survives a group kill of the
// engine, and each case below leaves the slice empty. Only the case that kills
// the engine needs the stray sweep for that (muster #980). The other three pass
// with it off too: on a normal stop 2.6.6 ends its tool servers on the graceful
// signal that comes before the group kill, which is what clears the close case;
// for the refused create and the engine left behind the reason was not traced.
//
//	FLEET_SLICE_INTEGRATION=1        this host's user systemd manager
//	FLEET_OPENCODE_INTEGRATION=1     the real-runtime gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)

// sliceProbe is one operator tool server for these tests: the `__mcp` probe
// speaks the protocol, and once its input closes the shell execs a long sleep, so
// on 2.6.6 the server outlives a group kill of the engine unless the stray sweep
// reaches it. The report path is unique per test, which is how the probe's own
// process is found afterwards.
func sliceProbe(t *testing.T, name, report string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv, err := json.Marshal([]string{"/bin/sh", "-c", `"$0" "$@"; exec sleep 600`, exe, "__mcp", report})
	if err != nil {
		t.Fatal(err)
	}
	return `"` + name + `":{"type":"local","command":` + string(argv) + `}`
}

// sliceProbeServers parses the one probe server above.
func sliceProbeServers(t *testing.T, report string) OperatorToolServers {
	t.Helper()
	defs, err := ParseOperatorToolServers(json.RawMessage(`{` + sliceProbe(t, "probe", report) + `}`))
	if err != nil {
		t.Fatalf("parsing the tool server: %v", err)
	}
	return defs
}

// sliceCreate creates a session with the time a real 2.x runtime needs, not the
// 20 s a stand-in takes.
func sliceCreate(t *testing.T, d *Driver, key string) fleet.Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	sess, err := d.Create(ctx, testReq, key, fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir())})
	if err != nil {
		t.Fatalf("Create(%s): %v", key, err)
	}
	return sess
}

// pidsWithMarker is every process whose command line carries marker.
func pidsWithMarker(marker string) []int {
	var out []int
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile("/proc/" + e.Name() + "/cmdline")
		if err != nil {
			continue
		}
		if strings.Contains(strings.ReplaceAll(string(raw), "\x00", " "), marker) {
			out = append(out, pid)
		}
	}
	return out
}

// waitMarker waits for a process carrying marker to appear.
func waitMarker(t *testing.T, marker string) []int {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if pids := pidsWithMarker(marker); len(pids) > 0 {
			return pids
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no process carries %s", marker)
	return nil
}

// anyInSlice reports whether any of pids is in the named slice.
func anyInSlice(pids []int, name string) bool {
	for _, pid := range pids {
		raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
		if err != nil {
			continue
		}
		if strings.Contains(slicetest.Group(string(raw)), "/"+name+"/") {
			return true
		}
	}
	return false
}

// slicePids is every process in the named slice's cgroup tree: the slice's own
// cgroup.procs and those of every scope under it. A transient slice started with
// --collect is gone once its last scope exits, and a missing control group reads
// as none.
func slicePids(t *testing.T, name string) []int {
	t.Helper()
	out, err := exec.Command("systemctl", "--user", "show", "--value", "-p", "ControlGroup", name).CombinedOutput()
	if err != nil {
		return nil
	}
	group := strings.TrimSpace(string(out))
	if group == "" {
		return nil
	}
	var pids []int
	_ = filepath.WalkDir("/sys/fs/cgroup"+group, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "cgroup.procs" {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		for _, f := range strings.Fields(string(raw)) {
			if pid, err := strconv.Atoi(f); err == nil {
				pids = append(pids, pid)
			}
		}
		return nil
	})
	sort.Ints(pids)
	return pids
}

// waitSliceEmpty waits for the slice to hold nothing, up to 10 s.
func waitSliceEmpty(t *testing.T, name string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var pids []int
	for time.Now().Before(deadline) {
		if pids = slicePids(t, name); len(pids) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("slice %s still holds %v", name, pids)
}

// A tool server that ignores its closed input: the positive control, then a
// close that leaves the slice empty. It passes with the stray sweep off as well
// (the engine ends the tool server itself), so it says nothing about the sweep.
func TestRealSlice_AToolServerThatIgnoresItsClosedInputLeavesTheSlice(t *testing.T) {
	bin := requireV2Probe(t)
	name := slicetest.Real(t)
	report := filepath.Join(t.TempDir(), "report")
	d := v2StateDriver(t, bin, t.TempDir(),
		WithProviders([]string{builtinProvider}),
		WithSessionSlice(sessionslice.New(name, sessionslice.WithLogf(t.Logf))), withStraySweep(),
		WithOperatorToolServers(sliceProbeServers(t, report)))
	t.Cleanup(func() { _ = d.Shutdown() })

	sess := sliceCreate(t, d, "placed")
	probe := waitMarker(t, report)
	if !anyInSlice(probe, name) {
		t.Fatalf("the tool server %v is not in the slice %s", probe, name)
	}
	t.Logf("the tool server %v is in %s", probe, name)

	if _, err := d.Close(t.Context(), testReq, sess.SessionRef); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitSliceEmpty(t, name)
}

// The same tool server, and an engine that gets no chance to end it: SIGKILL, as
// a crash would. The slice has to empty before any close, by the sweep that runs
// when the engine ended by itself; with the stray sweep off (withoutStraySweep)
// the tool server stays and this case fails.
func TestRealSlice_AToolServerOfAnEngineThatDiedLeavesTheSlice(t *testing.T) {
	bin := requireV2Probe(t)
	name := slicetest.Real(t)
	report := filepath.Join(t.TempDir(), "report")
	d := v2StateDriver(t, bin, t.TempDir(),
		WithProviders([]string{builtinProvider}),
		WithSessionSlice(sessionslice.New(name, sessionslice.WithLogf(t.Logf))), withStraySweep(),
		WithOperatorToolServers(sliceProbeServers(t, report)))
	t.Cleanup(func() { _ = d.Shutdown() })

	sess := sliceCreate(t, d, "died")
	probe := waitMarker(t, report)
	if !anyInSlice(probe, name) {
		t.Fatalf("the tool server %v is not in the slice %s", probe, name)
	}
	t.Logf("the tool server %v is in %s", probe, name)

	known, ok := d.wasSeen(sess.ID)
	if !ok || known.srv == nil {
		t.Fatalf("no engine is known for %s", sess.ID)
	}
	pid := known.srv.proc.pid()
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("killing the engine %d: %v", pid, err)
	}
	waitGone(t, "the engine", pid)
	waitSliceEmpty(t, name)

	if _, err := d.Close(t.Context(), testReq, sess.SessionRef); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// A refused create: a second tool server exits at once, so the runtime cannot
// connect it and the create is refused. Whatever the engine and the probe it
// started leave behind, the slice must empty.
func TestRealSlice_ARefusedCreateLeavesTheSliceEmpty(t *testing.T) {
	bin := requireV2Probe(t)
	name := slicetest.Real(t)
	report := filepath.Join(t.TempDir(), "report")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dead, err := json.Marshal([]string{exe, "__exit"})
	if err != nil {
		t.Fatal(err)
	}
	defs, err := ParseOperatorToolServers(json.RawMessage(
		`{` + sliceProbe(t, "probe", report) + `,"dead":{"type":"local","command":` + string(dead) + `}}`))
	if err != nil {
		t.Fatalf("parsing the tool servers: %v", err)
	}
	d := v2StateDriver(t, bin, t.TempDir(),
		WithProviders([]string{builtinProvider}),
		WithSessionSlice(sessionslice.New(name, sessionslice.WithLogf(t.Logf))), withStraySweep(),
		WithOperatorToolServers(defs))
	t.Cleanup(func() { _ = d.Shutdown() })

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if _, err := d.Create(ctx, testReq, "refused", fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir())}); err == nil {
		t.Fatal("a create with a tool server that exits at once succeeded")
	}
	waitSliceEmpty(t, name)
}

// An engine left behind: a clean stop with adoption on leaves the engine (and
// its tool server) running; a second driver with adoption off, over the same
// state, stops them and its close leaves the slice empty.
func TestRealSlice_AnEngineLeftBehindIsStoppedAndTheSliceEmpties(t *testing.T) {
	bin := requireV2Probe(t)
	name := slicetest.Real(t)
	report := filepath.Join(t.TempDir(), "report")
	state := t.TempDir()
	launcher := sessionslice.New(name, sessionslice.WithLogf(t.Logf))
	open := func(adopt bool) *Driver {
		return v2StateDriver(t, bin, state,
			WithProviders([]string{builtinProvider}), WithAdoption(adopt),
			WithSessionSlice(launcher), withStraySweep(),
			WithOperatorToolServers(sliceProbeServers(t, report)))
	}
	d1 := open(true)
	sess := sliceCreate(t, d1, "left")
	if len(slicePids(t, name)) == 0 {
		t.Fatal("nothing is in the slice before the shutdown, so this proves nothing")
	}
	if err := d1.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	time.Sleep(2 * time.Second)
	if len(slicePids(t, name)) == 0 {
		t.Fatal("adoption left nothing behind, so this proves nothing")
	}
	t.Logf("the engine and its tool server outlived the service: %v", slicePids(t, name))

	d2 := open(false)
	t.Cleanup(func() { _ = d2.Shutdown() })
	if _, err := d2.Close(t.Context(), testReq, sess.SessionRef); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitSliceEmpty(t, name)
}
