//go:build unix

package keeper

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// The scripted agents the acceptance oracles need, selected by
// KEEPER_AGENT_MODE in the exec spec's environment (see agentMain). Every line
// is read and written as raw bytes; nothing here parses a protocol.

// agentEcho copies every line back byte for byte: empty lines, a trailing CR,
// NUL and bytes that are not UTF-8 all pass unchanged (acceptance oracle 4).
func agentEcho() int {
	r := bufio.NewReader(os.Stdin)
	w := bufio.NewWriter(os.Stdout)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			_, _ = w.Write(line)
			_ = w.Flush()
		}
		if err != nil {
			return 0
		}
	}
}

// agentGated reads nothing until KEEPER_AGENT_RELEASE appears, then copies each
// line and appends it to KEEPER_AGENT_LEDGER. It lets a test hold the keeper's
// writing goroutine on a full pipe (acceptance oracle 11).
func agentGated() int {
	release := os.Getenv("KEEPER_AGENT_RELEASE")
	ledger := os.Getenv("KEEPER_AGENT_LEDGER")
	for release != "" {
		if _, err := os.Stat(release); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	r := bufio.NewReader(os.Stdin)
	w := bufio.NewWriter(os.Stdout)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			if ledger != "" {
				f, ferr := os.OpenFile(ledger, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
				if ferr == nil {
					_, _ = f.Write(append(append([]byte(nil), lineBody(line)...), '\n'))
					_ = f.Close()
				}
			}
			_, _ = w.Write(line)
			_ = w.Flush()
		}
		if err != nil {
			return 0
		}
	}
}

// agentStubborn ignores the end of input and SIGTERM, so only SIGKILL ends it
// (acceptance oracle 6).
func agentStubborn() int {
	signal.Ignore(syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	for {
		time.Sleep(time.Hour)
	}
}

// agentTouch records that it ran, then exits. It proves a held child never runs
// its program (acceptance oracle 6).
func agentTouch() int {
	if p := os.Getenv("KEEPER_AGENT_TOUCH"); p != "" {
		_ = os.WriteFile(p, []byte("ran\n"), 0o600)
	}
	return 0
}

// lineBody drops one trailing LF, if any.
func lineBody(line []byte) []byte {
	if n := len(line); n > 0 && line[n-1] == '\n' {
		return line[:n-1]
	}
	return line
}

// startKeeperEnv starts a keeper with an environment and config of the test's
// choosing; the environment reaches the agent through the exec spec.
func startKeeperEnv(t *testing.T, dir string, env []string, cfg Config) *Handle {
	t.Helper()
	requireSockets(t)
	h, err := Start(StartOptions{
		Dir:    dir,
		Socket: testSocket(t),
		Argv:   []string{testExe(t), "__agent"},
		Env:    env,
		Config: cfg,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { stopTestKeeper(t, dir) })
	return h
}

// dialRaw connects to a keeper and reads its hello, without attaching.
func dialRaw(t *testing.T, dir string) (net.Conn, *bufio.Reader) {
	t.Helper()
	run, err := readRun(dir)
	if err != nil {
		t.Fatal(err)
	}
	if run.Socket == "" {
		t.Fatal("no socket in run.json")
	}
	c, err := net.DialTimeout("unix", run.Socket, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	br := bufio.NewReader(c)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	f, _, _, err := readFrame(br)
	if err != nil {
		_ = c.Close()
		t.Fatalf("read hello: %v", err)
	}
	if f.K != kHello {
		_ = c.Close()
		t.Fatalf("first frame = %q, want hello", f.K)
	}
	_ = c.SetReadDeadline(time.Time{})
	return c, br
}

// readFrames reads frames until pred is true, a bye arrives, or d passes.
func readFrames(cl *Client, d time.Duration, pred func(Frame) bool) []Frame {
	var seen []Frame
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		_ = cl.c.SetReadDeadline(deadline)
		f, _, err := cl.Next()
		if err != nil {
			break
		}
		seen = append(seen, f)
		if f.K == kBye {
			break
		}
		if pred != nil && pred(f) {
			break
		}
	}
	return seen
}

// outs collects out bodies until n are seen or d passes.
func outs(cl *Client, n int, d time.Duration) [][]byte {
	var got [][]byte
	deadline := time.Now().Add(d)
	for len(got) < n && time.Now().Before(deadline) {
		_ = cl.c.SetReadDeadline(deadline)
		f, body, err := cl.Next()
		if err != nil {
			break
		}
		if f.K == kOut {
			got = append(got, append([]byte(nil), body...))
		}
	}
	return got
}

func waitProcGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process %d is still alive", pid)
}

// TestIntegrationOpaqueLines is acceptance oracle 4's byte half: a keeper does
// not parse a line, so anything that is not JSON, not UTF-8, empty or ending in
// CR passes through unchanged.
func TestIntegrationOpaqueLines(t *testing.T) {
	dir := shortDir(t)
	startKeeperEnv(t, dir, []string{"KEEPER_AGENT_MODE=echo"}, Config{MaxLine: 1 << 20})

	cl, err := Attach(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	cases := [][]byte{
		[]byte(`{not json`),
		{0xff, 0xfe, 0x00, 0x01},
		{}, // empty line
		[]byte("ends in CR\r"),
		[]byte("plain"),
	}
	for i, line := range cases {
		if err := cl.Send(fmt.Sprintf("op-%d", i), line, nil, nil); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	got := outs(cl, len(cases), 10*time.Second)
	if len(got) != len(cases) {
		t.Fatalf("got %d lines, want %d: %q", len(got), len(cases), got)
	}
	for i := range cases {
		if !bytes.Equal(got[i], cases[i]) {
			t.Fatalf("line %d = %q, want %q", i, got[i], cases[i])
		}
	}
}

// TestIntegrationTrimDrop is acceptance oracle 5: two interleaved conversations
// on one agent, the caller copies and trims; no file keeps a trimmed record's
// bytes, and attaching from 0 answers with a drop before the rest.
func TestIntegrationTrimDrop(t *testing.T) {
	dir := shortDir(t)
	startTestKeeper(t, dir)

	cl, err := Attach(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	aTok := "TRIMA-9f3c1a2b"
	bTok := "TRIMB-71de55c0"
	for _, m := range []struct {
		id   string
		line string
	}{
		{"a1", "alpha " + aTok},
		{"b1", "bravo " + bTok},
		{"a2", "alpha2 " + aTok},
		{"b2", "bravo2 " + bTok},
	} {
		if err := cl.Send(m.id, []byte(m.line), nil, nil); err != nil {
			t.Fatalf("send %s: %v", m.id, err)
		}
	}

	// Collect the four replies; the third is conversation A's last record.
	var outSeqs []uint64
	deadline := time.Now().Add(10 * time.Second)
	for len(outSeqs) < 4 && time.Now().Before(deadline) {
		_ = cl.c.SetReadDeadline(deadline)
		f, _, rerr := cl.Next()
		if rerr != nil {
			t.Fatalf("read: %v", rerr)
		}
		if f.K == kBye {
			t.Fatalf("keeper said bye: %+v", f)
		}
		if f.K == kOut {
			outSeqs = append(outSeqs, f.S)
		}
	}
	if len(outSeqs) != 4 {
		t.Fatalf("saw %d replies, want 4", len(outSeqs))
	}
	through := outSeqs[2] // conversation A's second reply

	if err := cl.Trim(through); err != nil {
		t.Fatal(err)
	}
	tr := readFrames(cl, 10*time.Second, func(f Frame) bool { return f.K == kTrimmed })
	if n := len(tr); n == 0 || tr[n-1].K != kTrimmed || tr[n-1].Through != through || tr[n-1].Error != "" {
		t.Fatalf("trim answer = %+v, want trimmed through %d", tr, through)
	}

	// No file under the directory holds a byte of a trimmed record.
	err = filepath.Walk(dir, func(path string, info os.FileInfo, werr error) error {
		if werr != nil || info.IsDir() {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if bytes.Contains(b, []byte(aTok)) {
			return fmt.Errorf("trimmed token %q is still in %s", aTok, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Attaching from 0 is answered with a drop, then the rest.
	cl2, err := Attach(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cl2.Close()
	replay := readFrames(cl2, 10*time.Second, func(f Frame) bool { return f.K == kOut || f.K == kLive })
	if len(replay) == 0 || replay[0].K != kDrop {
		t.Fatalf("first frame after attaching from 0 = %+v, want drop", replay)
	}
	if replay[0].Trimmed != through {
		t.Fatalf("drop trimmed = %d, want %d", replay[0].Trimmed, through)
	}
	if replay[0].Through > replay[0].Trimmed {
		t.Fatalf("drop through %d > trimmed %d", replay[0].Through, replay[0].Trimmed)
	}

	// Both conversations go on.
	if err := cl2.Send("a3", []byte("alpha3 "+aTok), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := cl2.Send("b3", []byte("bravo3 "+bTok), nil, nil); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(10 * time.Second)
	var sawA3, sawB3 bool
	for time.Now().Before(deadline) && !(sawA3 && sawB3) {
		_ = cl2.c.SetReadDeadline(deadline)
		f, body, rerr := cl2.Next()
		if rerr != nil {
			t.Fatalf("read: %v", rerr)
		}
		if f.K == kOut {
			if bytes.Contains(body, []byte("alpha3")) {
				sawA3 = true
			}
			if bytes.Contains(body, []byte("bravo3")) {
				sawB3 = true
			}
		}
	}
	if !sawA3 || !sawB3 {
		t.Fatalf("both conversations must go on: a3=%v b3=%v", sawA3, sawB3)
	}
}

// TestPickProtocol pins the version choice (acceptance oracle 7).
func TestPickProtocol(t *testing.T) {
	if got := pickProtocol([]int{2, 3}); got != 0 {
		t.Fatalf("pickProtocol([2 3]) = %d, want 0", got)
	}
	if got := pickProtocol([]int{1, 2}); got != Protocol {
		t.Fatalf("pickProtocol([1 2]) = %d, want %d", got, Protocol)
	}
	if got := pickProtocol(nil); got != 0 {
		t.Fatalf("pickProtocol(nil) = %d, want 0", got)
	}
}

// TestIntegrationNoCommonVersion is the rest of acceptance oracle 7: a service
// that speaks no version the keeper offers does not attach, and Stop still ends
// the keeper by the lock and run.json alone.
func TestIntegrationNoCommonVersion(t *testing.T) {
	dir := shortDir(t)
	startTestKeeper(t, dir)

	c, br := dialRaw(t, dir)
	if err := writeFrame(c, Frame{K: kAttach, Protocol: 2, From: 0}, nil, nil); err != nil {
		t.Fatal(err)
	}
	f, _, _, err := readFrame(br)
	if err != nil {
		t.Fatalf("read answer: %v", err)
	}
	if f.K != kBye {
		t.Fatalf("answer to a version we do not speak = %+v, want bye", f)
	}
	_ = c.Close()

	run, rerr := readRun(dir)
	if rerr != nil {
		t.Fatal(rerr)
	}
	var agentPid int
	if run.Agent != nil {
		agentPid = run.Agent.Pid
	}

	if err := Stop(dir); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s, _, ierr := Inspect(dir); ierr == nil && s != Alive {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if s, _, ierr := Inspect(dir); ierr != nil || s == Alive {
		t.Fatalf("keeper still alive after Stop: %v %v", s, ierr)
	}
	if agentPid > 0 {
		waitProcGone(t, agentPid)
	}
}

// TestIntegrationHandover is acceptance oracle 10: an unattached connection and
// a bad attach leave the live one alone; a valid second attach replaces it.
func TestIntegrationHandover(t *testing.T) {
	dir := shortDir(t)
	startTestKeeper(t, dir)

	cl1, err := Attach(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cl1.Close()

	// A second client connects and never attaches.
	c2, _ := dialRaw(t, dir)
	defer c2.Close()

	// A third sends a bad attach.
	c3, br3 := dialRaw(t, dir)
	defer c3.Close()
	if err := writeFrame(c3, Frame{K: kAttach, Protocol: 99, From: 0}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if f, _, _, rerr := readFrame(br3); rerr != nil || f.K != kBye {
		t.Fatalf("bad attach answer = %+v (%v), want bye", f, rerr)
	}

	// The first client's sends still work.
	if err := cl1.Send("h1", []byte("first"), nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := outs(cl1, 1, 10*time.Second); len(got) != 1 || string(got[0]) != "echo:first" {
		t.Fatalf("first client out = %q", got)
	}

	// A valid second attach replaces the first.
	cl2, err := Attach(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cl2.Close()
	bye := readFrames(cl1, 10*time.Second, func(f Frame) bool { return f.K == kBye })
	if n := len(bye); n == 0 || bye[n-1].Reason != "replaced" {
		t.Fatalf("first client's goodbye = %+v, want replaced", bye)
	}
}

// TestIntegrationSettleStubborn is acceptance oracle 6: a keeper killed while a
// SIGTERM-ignoring agent runs; the next start ends that agent before starting
// its own, and the sequence continues.
func TestIntegrationSettleStubborn(t *testing.T) {
	dir := shortDir(t)
	startKeeperEnv(t, dir, []string{"KEEPER_AGENT_MODE=stubborn"}, Config{})

	run, err := readRun(dir)
	if err != nil {
		t.Fatal(err)
	}
	if run.Agent == nil || run.Agent.Pid == 0 {
		t.Fatal("no agent recorded in run.json")
	}
	oldPid := run.Agent.Pid

	// Kill the keeper, not the agent: the lock frees, the agent stays.
	if err := syscall.Kill(run.Keeper.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, derr := Attach(dir, 0); derr != nil {
			break
		} else {
			_ = c.Close()
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The next start ends the stubborn agent before it starts its own.
	startKeeperEnv(t, dir, []string{"KEEPER_AGENT_MODE=echo"}, Config{})
	waitProcGone(t, oldPid)

	// The sequence continues.
	cl, err := Attach(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	if err := cl.Send("s1", []byte("after"), nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := outs(cl, 1, 10*time.Second); len(got) != 1 || string(got[0]) != "echo:after" {
		t.Fatalf("continuation out = %q", got)
	}
}

// TestSettleReusedPidNotSignalled is acceptance oracle 6's second part: a live
// pid whose start time differs from run.json is a reused id, and nothing is
// signalled.
func TestSettleReusedPidNotSignalled(t *testing.T) {
	dir := shortDir(t)
	run := Run{
		V: RunVersion, Boot: "boot-x", Run: "r", Socket: "/nonexistent",
		Agent: &AgentInfo{Pid: os.Getpid(), Started: "1999-01-01T00:00:00Z", Pgrp: os.Getpid()},
	}
	if err := writeRun(dir, run); err != nil {
		t.Fatal(err)
	}
	k := &keeper{dir: dir}
	code, ec := k.settle("boot-x")
	if code != 0 || ec != "" {
		t.Fatalf("settle with a reused pid = (%d, %q), want (0, \"\")", code, ec)
	}
	// Reaching here proves the test process was not signalled.
}

// TestSettleOtherBootGone is the "another boot" row: a differing boot id proves
// the agent cannot still be running.
func TestSettleOtherBootGone(t *testing.T) {
	dir := shortDir(t)
	run := Run{
		V: RunVersion, Boot: "boot-a", Run: "r", Socket: "/nonexistent",
		Agent: &AgentInfo{Pid: os.Getpid(), Started: "", Pgrp: os.Getpid()},
	}
	if err := writeRun(dir, run); err != nil {
		t.Fatal(err)
	}
	k := &keeper{dir: dir}
	if code, ec := k.settle("boot-b"); code != 0 || ec != "" {
		t.Fatalf("settle across boots = (%d, %q), want (0, \"\")", code, ec)
	}
}

// TestExecHeldNeverRuns is acceptance oracle 6's third part: a held child whose
// release pipe closes first exits without running its program.
func TestExecHeldNeverRuns(t *testing.T) {
	touch := filepath.Join(t.TempDir(), "ran")
	specR, specW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	relR, relW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(testExe(t), KeeperExecArg)
	cmd.ExtraFiles = []*os.File{specR, relR}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	spec := execSpec{Argv: []string{testExe(t), "__agent"}, Env: []string{"KEEPER_AGENT_MODE=touch", "KEEPER_AGENT_TOUCH=" + touch}}
	if err := json.NewEncoder(specW).Encode(spec); err != nil {
		t.Fatal(err)
	}
	_ = specW.Close()
	_ = specR.Close()
	// Close the release pipe without writing: the child must not run.
	_ = relW.Close()
	_ = relR.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("keeper-exec exited: %v", err)
	}
	if _, err := os.Stat(touch); err == nil {
		t.Fatalf("the held program ran (%s exists)", touch)
	}
}

// TestIntegrationWaiting is acceptance oracle 11: while the agent is not
// reading, one line is being written and two wait; a fourth send is refused,
// a new attach names the writing line and cannot find the other two, and once
// the agent reads it sees only the first.
func TestIntegrationWaiting(t *testing.T) {
	dir := shortDir(t)
	release := filepath.Join(dir, "release")
	ledger := filepath.Join(dir, "agent.ledger")
	startKeeperEnv(t, dir, []string{
		"KEEPER_AGENT_MODE=gated",
		"KEEPER_AGENT_RELEASE=" + release,
		"KEEPER_AGENT_LEDGER=" + ledger,
	}, Config{MaxLine: 8 << 20, MaxWaiting: 2})

	cl, err := Attach(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	// A line larger than a pipe buffer: the write blocks while the agent looks
	// away, so one line is in progress and the next two wait.
	big := bytes.Repeat([]byte("x"), 4<<20)

	if err := cl.Send("w1", big, nil, nil); err != nil {
		t.Fatal(err)
	}
	// The `in` record appears just as the writing goroutine blocks, so from
	// here the channel cannot drain until the agent reads.
	inw1 := readFrames(cl, 10*time.Second, func(f Frame) bool { return f.K == kIn && f.ID == "w1" })
	if n := len(inw1); n == 0 || inw1[n-1].K != kIn {
		t.Fatalf("no in record for w1: %+v", inw1)
	}
	w1seq := inw1[len(inw1)-1].S

	if err := cl.Send("w2", big, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := cl.Send("w3", big, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := cl.Send("w4", big, nil, nil); err != nil {
		t.Fatal(err)
	}
	res := readFrames(cl, 10*time.Second, func(f Frame) bool { return f.K == kResult && f.ID == "w4" })
	last := res[len(res)-1]
	if last.K != kResult || last.Error != "busy" {
		t.Fatalf("fourth send answer = %+v, want result busy", last)
	}

	// A new service attaches: attached.writing names the first, and the two
	// waiting ids are in no file.
	cl2, err := Attach(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cl2.Close()
	if cl2.Attached.Writing == nil || *cl2.Attached.Writing != w1seq {
		t.Fatalf("attached.writing = %v, want %d", cl2.Attached.Writing, w1seq)
	}
	recs, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Head.ID == "w2" || r.Head.ID == "w3" {
			t.Fatalf("waiting line %q is in the journal", r.Head.ID)
		}
	}

	// Let the agent read: sent arrives for the first, and its ledger holds only
	// that one line.
	if err := os.WriteFile(release, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sent := readFrames(cl2, 20*time.Second, func(f Frame) bool { return f.K == kSent && f.Of == w1seq })
	if n := len(sent); n == 0 || sent[n-1].K != kSent {
		t.Fatalf("no sent record for w1: %+v", sent)
	}
	wantLedger := append(append([]byte(nil), big...), '\n')
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if b, rerr := os.ReadFile(ledger); rerr == nil && len(b) >= len(wantLedger) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	lb, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(lb, wantLedger) {
		t.Fatalf("agent ledger = %d bytes, want %d", len(lb), len(wantLedger))
	}
}
