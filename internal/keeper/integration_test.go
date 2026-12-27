//go:build unix

package keeper

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/filelock"
	"github.com/futurelastic/muster/internal/sessionslice"
	"github.com/futurelastic/muster/internal/sessionslice/slicetest"
)

// ---- Oracle 1: the turn survives the service.

// TestIntegrationRestart kills a service process while the agent is writing. A
// second service attaches from the first one's last sequence number, and between
// them they have every line in both directions once, as the agent's own ledger
// has them.
func TestIntegrationRestart(t *testing.T) {
	needSockets(t)
	dir, side := tempDir(t), tempDir(t)
	ledger, log := filepath.Join(side, "agent"), filepath.Join(side, "log")
	service := exec.Command(testExe(t), argService)
	service.Env = []string{"DIR=" + dir, "SOCKET=" + testSocket(t), "LEDGER=" + ledger, "LOG=" + log, "SENDS=hello,,go 3000"}
	service.Stderr = os.Stderr
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := Stop(dir); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})

	readLog := func() []got {
		b, _ := os.ReadFile(log)
		var all []got
		for _, line := range bytes.SplitAfter(b, []byte("\n")) {
			var s seen
			if !bytes.HasSuffix(line, []byte("\n")) || json.Unmarshal(line, &s) != nil {
				break // the last entry may be half written
			}
			all = append(all, got{Frame{K: s.K, S: s.S, ID: s.ID}, s.Body})
		}
		return all
	}
	if !waitFor(func() bool { return len(readLog()) > 200 }) {
		t.Fatal("the first service received nothing")
	}
	if err := service.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = service.Wait()
	written, err := os.ReadFile(ledger + ".out")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(written, []byte("done\n")) {
		t.Fatal("the agent had finished before the service was killed; nothing was proved")
	}

	all := readLog()
	if s, _, err := Inspect(dir); err != nil || s != Alive {
		t.Fatalf("Inspect after the service was killed = %v, %v", s, err)
	}
	cl := attach(t, dir, last(all).S+1)
	all = append(all, until(t, cl, "the end of the turn", outLine("done"))...)

	next := uint64(1)
	for _, g := range all {
		if g.S == 0 {
			continue
		}
		if g.S != next {
			t.Fatalf("record %d follows %d", g.S, next-1)
		}
		next++
	}
	for dirn, k := range map[string]string{".in": kIn, ".out": kOut} {
		want, err := os.ReadFile(ledger + dirn)
		if err != nil {
			t.Fatal(err)
		}
		if have := bodies(all, k); !bytes.Equal(have, want) {
			t.Fatalf("%s records are %d bytes, the agent's ledger%s is %d", k, len(have), dirn, len(want))
		}
	}
}

// TestIntegrationResumedKeeperHasNoExit: the run before ended, this one did not.
func TestIntegrationResumedKeeperHasNoExit(t *testing.T) {
	dir := tempDir(t)
	first := startMode(t, dir, "echo", Config{})
	if err := Stop(dir); err != nil {
		t.Fatal(err)
	}
	s, exit, err := Inspect(dir)
	if err != nil || s != Ended || exit == nil || exit.Code == nil || *exit.Code != 0 {
		t.Fatalf("Inspect after Stop = %v, %+v, %v, want ended by itself at the end of its input", s, exit, err)
	}
	second := startMode(t, dir, "echo", Config{})
	if second.Run.Run == first.Run.Run {
		t.Fatal("two runs have one id")
	}
	cl := attach(t, dir, 0)
	if cl.Hello.Exited != nil {
		t.Fatalf("hello of a running agent says it exited: %+v", cl.Hello.Exited)
	}
	all := until(t, cl, "live", kind(kLive))
	if starts := bytes.Count([]byte(fmt.Sprint(all)), []byte(`"k":"start"`)); starts != 2 {
		t.Fatalf("%d start records for two runs: %v", starts, all)
	}
	send(t, cl, "x", "still here")
	until(t, cl, "the echo", outLine("still here"))
}

// TestIntegrationExit: the exit is the last record of the run, after every line,
// and the keeper goes once a service has been sent it.
func TestIntegrationExit(t *testing.T) {
	dir, side := tempDir(t), tempDir(t)
	outFile, errFile := filepath.Join(side, "out"), filepath.Join(side, "err")
	var lines []byte
	for i := 0; i < 5000; i++ {
		lines = append(lines, fmt.Sprintf("line %d\n", i)...)
	}
	lines = append(lines, "no newline at the end"...)
	if err := errors.Join(os.WriteFile(outFile, lines, 0o600), os.WriteFile(errFile, []byte("went wrong\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	h := startMode(t, dir, "exits", Config{}, "OUT="+outFile, "ERR="+errFile)
	cl := attach(t, dir, 0)
	all := until(t, cl, "goodbye", kind(kBye))
	if last(all).Reason != byeStopping {
		t.Fatalf("goodbye = %v", last(all))
	}
	if have := bodies(all, kOut); !bytes.Equal(have, append(lines, '\n')) {
		t.Fatalf("%d bytes of lines, want %d", len(have), len(lines)+1)
	}
	var exit, tail got
	for _, g := range all {
		if exit.K != "" && g.S > exit.S {
			t.Fatalf("a record after the exit: %v", g)
		}
		switch g.K {
		case kExit:
			exit = g
		case kStderr:
			tail = g
		}
	}
	if exit.Code == nil || *exit.Code != 3 {
		t.Fatalf("exit = %v, want code 3", exit)
	}
	if string(tail.body) != "went wrong\n" {
		t.Fatalf("standard error tail = %q", tail.body)
	}
	if free, err := waitLockFree(dir, 5*time.Second); err != nil || !free {
		t.Fatalf("the keeper stayed after the exit was sent: %v", err)
	}
	if _, err := os.Stat(h.Socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket is still there: %v", err)
	}
	if s, code, err := Inspect(dir); err != nil || s != Ended || code == nil || *code.Code != 3 {
		t.Fatalf("Inspect = %v, %v, %v", s, code, err)
	}
	// It was collected: an ended keeper left in the process table reads as alive
	// to anything that only asks whether the id exists.
	if !waitFor(func() bool { return errors.Is(syscall.Kill(h.Run.Keeper.Pid, 0), syscall.ESRCH) }) {
		t.Fatal("the ended keeper was never collected")
	}
}

// ---- Oracle 2: one keeper per directory.

func TestIntegrationHeld(t *testing.T) {
	dir := tempDir(t)
	first := startMode(t, dir, "echo", Config{})
	cl := attach(t, dir, 0)
	if _, err := Start(keeperOptions(t, dir, "echo", Config{})); !errors.Is(err, ErrHeld) {
		t.Fatalf("second Start = %v, want ErrHeld", err)
	}
	run, err := readRun(dir)
	if err != nil || run.Run != first.Run.Run || run.Agent.Pid != first.Run.Agent.Pid {
		t.Fatalf("the refused start changed run.json: %+v, %v", run, err)
	}
	send(t, cl, "x", "goes on")
	until(t, cl, "the first keeper's echo", outLine("goes on"))
}

// ---- Oracle 3: secrets.

// TestIntegrationSecrets: a tool server's environment and headers, the agent's
// own environment and both of its outputs. The agent gets the values; the files
// and the service get names.
func TestIntegrationSecrets(t *testing.T) {
	const (
		envValue    = "env-secret-0123456789"
		headerValue = "Bearer header-secret-abcdef"
		ownValue    = "own-secret-zyxwvut"
		shortValue  = "tiny"
	)
	dir, side := tempDir(t), tempDir(t)
	ledger := filepath.Join(side, "agent")
	outFile, errFile := filepath.Join(side, "out"), filepath.Join(side, "err")
	// The agent repeats its own secret on both outputs before anything is sent.
	if err := errors.Join(
		os.WriteFile(outFile, []byte("my key is "+ownValue+"\n"), 0o600),
		os.WriteFile(errFile, []byte("error: key "+ownValue+" and "+envValue+"\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	opt := keeperOptions(t, dir, "files", Config{}, "LEDGER="+ledger, "OUT="+outFile, "ERR="+errFile, "KEY="+ownValue)
	opt.Mask = []Mask{{Name: "KEY", Value: ownValue}}
	start(t, opt)
	cl := attach(t, dir, 0)

	masks := []Mask{{Name: "TOOL_ENV", Value: envValue}, {Name: "Authorization", Value: headerValue}, {Name: "DEBUG", Value: shortValue}}
	line := `{"env":{"TOOL_ENV":"` + envValue + `"},"headers":{"Authorization":"` + headerValue + `"},"debug":"` + shortValue + `"}`
	form := `{"env":{"TOOL_ENV":"[secret:TOOL_ENV]"},"headers":{"Authorization":"[secret:Authorization]"},"debug":"` + shortValue + `"}`

	// A recorded form that still holds a value is refused, and one that holds
	// only a short value is not.
	if err := cl.Send("bad", []byte(line), []byte(line), masks); err != nil {
		t.Fatal(err)
	}
	if err := cl.Send("good", []byte(line), []byte(form), masks); err != nil {
		t.Fatal(err)
	}
	all := until(t, cl, "the echo", func(g got) bool { return g.K == kOut && strings.HasPrefix(string(g.body), "{") })
	if string(last(all).body) != form {
		t.Fatalf("the echo reached the service as %s, want the masked %s", last(all).body, form)
	}
	refused := false
	for _, g := range all {
		refused = refused || (g.K == kResult && g.ID == "bad" && g.Error == "mask")
		if g.K == kIn && (g.ID != "good" || string(g.body) != form) {
			t.Fatalf("recorded %v, want %s", g, form)
		}
	}
	if !refused {
		t.Fatalf("the form that held a value was not refused: %v", all)
	}
	// A later line without masks of its own, or with a form that forgot one.
	send(t, cl, "again", "repeat "+headerValue)
	if got := last(until(t, cl, "the second echo", kind(kOut))); string(got.body) != "repeat [secret:Authorization]" {
		t.Fatalf("a later line = %v", got)
	}
	if err := cl.Send("form", []byte("x"), []byte("form with "+envValue), nil); err != nil {
		t.Fatal(err)
	}
	until(t, cl, "the third echo", outLine("x"))

	if err := cl.Stop(0); err != nil {
		t.Fatal(err)
	}
	all = until(t, cl, "goodbye", kind(kBye))
	tail := ""
	for _, g := range all {
		if g.K == kStderr {
			tail = string(g.body)
		}
	}
	if tail != "error: key [secret:KEY] and [secret:TOOL_ENV]\n" {
		t.Fatalf("standard error tail = %q", tail)
	}

	got, err := os.ReadFile(ledger + ".in")
	if err != nil {
		t.Fatal(err)
	}
	if want := line + "\nrepeat " + headerValue + "\nx\n"; string(got) != want {
		t.Fatalf("the agent received %q, want %q", got, want)
	}
	for _, v := range []string{envValue, headerValue, ownValue} {
		if at := whereOnDisk(t, dir, v); at != nil {
			t.Errorf("%q is on disk in %v", v, at)
		}
	}
	for _, name := range []string{"TOOL_ENV", "Authorization", "KEY"} {
		if at := whereOnDisk(t, dir, "[secret:"+name+"]"); at == nil {
			t.Errorf("the name %s is nowhere on disk", name)
		}
	}
}

// TestIntegrationSecretAcrossACut puts a value over the 4 KiB edge of an oversize
// line and over the edge of the standard-error tail, at every offset near it
// where a part could be left, and after values whose replacement is shorter.
func TestIntegrationSecretAcrossACut(t *testing.T) {
	const value = "SECRETSECRETSECRETVALUE!" // 24 bytes; its replacement is 10
	side := tempDir(t)
	for _, shift := range []int{-23, -12, -1, 0, 5, 12, 20, 60} {
		t.Run(fmt.Sprint(shift), func(t *testing.T) {
			dir := tempDir(t)
			outFile, errFile := filepath.Join(side, fmt.Sprint("out", shift)), filepath.Join(side, fmt.Sprint("err", shift))
			many := strings.Repeat(value+".", 5)
			head := many + strings.Repeat("a", keepCut+shift-len(many)) + value + strings.Repeat("b", 9000)
			end := strings.Repeat("c", 9000) + value + strings.Repeat("d", keepCut+shift-len(many)) + many
			if err := errors.Join(os.WriteFile(outFile, []byte(head+"\n"), 0o600), os.WriteFile(errFile, []byte(end), 0o600)); err != nil {
				t.Fatal(err)
			}
			opt := keeperOptions(t, dir, "exits", Config{MaxLine: 8000}, "OUT="+outFile, "ERR="+errFile)
			opt.Mask = []Mask{{Name: "K", Value: value}}
			start(t, opt)
			all := until(t, attach(t, dir, 0), "goodbye", kind(kBye))
			var cut, tail got
			for _, g := range all {
				switch g.K {
				case kCut:
					cut = g
				case kStderr:
					tail = g
				}
			}
			if cut.Size != int64(len(head)) || len(cut.body) == 0 || len(cut.body) > keepCut || len(tail.body) == 0 || len(tail.body) > keepCut {
				t.Fatalf("cut = size %d with %d bytes, tail = %d bytes", cut.Size, len(cut.body), len(tail.body))
			}
			for what, b := range map[string][]byte{"the cut": cut.body, "the tail": tail.body} {
				for i := 0; i+4 <= len(value); i++ {
					if bytes.Contains(b, []byte(value[i:i+4])) {
						t.Errorf("%s holds %q of the value", what, value[i:i+4])
					}
				}
			}
			if at := whereOnDisk(t, dir, value[:4]); at != nil {
				t.Errorf("a part of the value is in %v", at)
			}
		})
	}
}

// ---- Oracle 4: any bytes. (The dependency half is in deps_test.go.)

// TestIntegrationOpaqueLines sends lines that mean nothing, faster than the agent
// takes them, to a keeper with every limit at its default.
func TestIntegrationOpaqueLines(t *testing.T) {
	dir := tempDir(t)
	ledger := filepath.Join(tempDir(t), "agent")
	startMode(t, dir, "echo", Config{}, "LEDGER="+ledger)
	cl := attach(t, dir, 0)
	lines := [][]byte{
		[]byte(`{not json`),
		{0xff, 0xfe, 0x00, 0x01},
		{},
		[]byte("ends in CR\r"),
		[]byte(`{"k":"exit","n":5}`),
		bytes.Repeat([]byte("long "), 1<<20),
		[]byte("last"),
	}
	for i, line := range lines {
		if err := cl.Send(fmt.Sprint(i), line, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	all := until(t, cl, "the last line back", outLine("last"))
	var want []byte
	for _, line := range lines {
		want = append(append(want, line...), '\n')
	}
	if !bytes.Equal(bodies(all, kOut), want) {
		t.Errorf("the lines back differ: %v", all)
	}
	if !bytes.Equal(bodies(all, kIn), want) {
		t.Errorf("the lines recorded on their way in differ: %v", all)
	}
	got, err := os.ReadFile(ledger + ".in")
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("the agent read %d bytes, want %d (%v)", len(got), len(want), err)
	}

	// An empty recorded form is a form, not the absence of one.
	if err := cl.Send("empty", []byte("said"), []byte{}, nil); err != nil {
		t.Fatal(err)
	}
	for _, g := range until(t, cl, "the echo", outLine("said")) {
		if g.K == kIn && len(g.body) != 0 {
			t.Errorf("recorded %v, want the empty form", g)
		}
	}
	// What cannot be sent is refused by name, and the connection goes on.
	if err := cl.Send("lf", []byte("two\nlines"), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := cl.Send("big", make([]byte, defaultMaxLine+1), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := writeFrame(cl.c, Frame{K: "later", ID: "what"}, []byte("body"), nil); err != nil {
		t.Fatal(err)
	}
	send(t, cl, "after", "after")
	answers := map[string]string{}
	for _, g := range until(t, cl, "the line after", outLine("after")) {
		if g.K == kResult {
			answers[g.ID] = g.Error
		}
	}
	if answers["lf"] != "bad-line" || answers["big"] != "too-large" || answers["what"] != "unknown" {
		t.Errorf("answers = %v", answers)
	}
}

// ---- Oracle 5: several sessions on one agent.

func TestIntegrationTrimDrop(t *testing.T) {
	dir := tempDir(t)
	startMode(t, dir, "echo", Config{})
	cl := attach(t, dir, 0)
	const a, b = "TRIMA-9f3c1a2b", "TRIMB-71de55c0"
	for i, line := range []string{"alpha " + a, "bravo " + b, "alpha2 " + a, "bravo2 " + b} {
		send(t, cl, fmt.Sprint(i), line)
	}
	all := until(t, cl, "the last reply", outLine("bravo2 "+b))
	var through uint64
	for _, g := range all {
		if g.K == kOut && string(g.body) == "alpha2 "+a {
			through = g.S
		}
	}
	if err := cl.Trim(through); err != nil {
		t.Fatal(err)
	}
	if done := last(until(t, cl, "trimmed", kind(kTrimmed))); done.Through != through || done.Error != "" {
		t.Fatalf("trimmed = %v, want through %d", done, through)
	}
	if at := whereOnDisk(t, dir, a); at != nil {
		t.Fatalf("a trimmed record is still in %v", at)
	}
	kept, err := OpenJournal(dir)
	if err != nil || len(kept.Records) == 0 || kept.Records[0].Seq != through+1 {
		t.Fatalf("kept from %v, %v, want %d", kept.Records, err, through+1)
	}

	// From the start again: what was trimmed is one drop, and the rest follows.
	cl2 := attach(t, dir, 0)
	all = until(t, cl2, "live", kind(kLive))
	if all[0].K != kDrop || all[0].Through != through || all[0].Trimmed != through || all[0].Lines != 0 {
		t.Fatalf("first frame = %v, want a drop through %d", all[0], through)
	}
	if all[1].S != through+1 {
		t.Fatalf("after the drop comes %v, want record %d", all[1], through+1)
	}
	// Both conversations go on, and a trim below the floor changes nothing.
	send(t, cl2, "a3", "alpha3")
	send(t, cl2, "b3", "bravo3")
	until(t, cl2, "alpha3", outLine("alpha3"))
	until(t, cl2, "bravo3", outLine("bravo3"))
	if err := cl2.Trim(1); err != nil {
		t.Fatal(err)
	}
	if done := last(until(t, cl2, "trimmed", kind(kTrimmed))); done.Error != "" {
		t.Fatalf("a trim below the floor = %v", done)
	}
	// A trim past the newest record is a mistake in the driver.
	if err := cl2.Trim(1 << 40); err != nil {
		t.Fatal(err)
	}
	if bye := last(until(t, cl2, "goodbye", kind(kBye))); bye.Reason != byeBadCursor {
		t.Fatalf("goodbye = %v", bye)
	}
}

// ---- Oracle 6: a keeper that died.

// TestIntegrationSettleStubborn: the keeper is killed and its agent ignores both
// the end of its input and SIGTERM. The next start ends it first.
func TestIntegrationSettleStubborn(t *testing.T) {
	dir := tempDir(t)
	old := startMode(t, dir, "stubborn", Config{})
	killKeeper(t, old)
	if !running(t, old.Run.Agent.Pid) {
		t.Fatal("the agent ended with its keeper; nothing is proved")
	}
	if s, _, err := Inspect(dir); err != nil || s != Gone {
		t.Fatalf("Inspect = %v, %v, want gone", s, err)
	}
	startMode(t, dir, "echo", Config{})
	if running(t, old.Run.Agent.Pid) {
		t.Fatal("the earlier agent still runs beside the new one")
	}
	cl := attach(t, dir, 0)
	all := until(t, cl, "live", kind(kLive))
	if len(all) != 3 || all[0].S != 1 || all[1].S != 2 || all[1].K != kStart {
		t.Fatalf("the sequence does not go on: %v", all)
	}
	send(t, cl, "x", "after")
	until(t, cl, "the echo", outLine("after"))
}

// TestIntegrationSettleGroup: the agent's own process is gone, and what it
// started in its group is not. The next start ends that too.
func TestIntegrationSettleGroup(t *testing.T) {
	dir := tempDir(t)
	pidFile := filepath.Join(tempDir(t), "pid")
	first := startMode(t, dir, "leaves", Config{}, "PIDFILE="+pidFile)
	until(t, attach(t, dir, 0), "goodbye", kind(kBye))
	if free, err := waitLockFree(dir, 5*time.Second); err != nil || !free {
		t.Fatalf("the keeper did not end: %v", err)
	}
	child := readPid(t, pidFile)
	if running(t, first.Run.Agent.Pid) || !running(t, child) {
		t.Fatal("the agent should be gone and its child not")
	}
	startMode(t, dir, "echo", Config{})
	if running(t, child) {
		t.Fatal("a process of the earlier agent still runs beside the new one")
	}
}

// TestIntegrationSettleRefuses: a process in the group that is older than the
// agent is not the agent's. It is not signalled, and no agent is started over it.
func TestIntegrationSettleRefuses(t *testing.T) {
	needSockets(t)
	dir := tempDir(t)
	pidFile := filepath.Join(tempDir(t), "pid")
	leader := exec.Command(testExe(t), argAgent)
	leader.Env = []string{"AGENT=leaves", "PIDFILE=" + pidFile}
	ownGroup(leader)
	if err := leader.Run(); err != nil {
		t.Fatal(err)
	}
	pgrp, child := leader.Process.Pid, readPid(t, pidFile)
	t.Cleanup(func() { endGroup(pgrp, 0) })

	time.Sleep(1100 * time.Millisecond) // start times are to the second on macOS
	younger := exec.Command(testExe(t), argAgent)
	younger.Env = []string{"AGENT=stubborn"}
	if err := younger.Start(); err != nil {
		t.Fatal(err)
	}
	started, err := processStart(younger.Process.Pid)
	_ = younger.Process.Kill()
	_ = younger.Wait()
	if err != nil {
		t.Fatal(err)
	}
	boot, err := bootID()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeRun(dir, Run{Boot: boot, Run: "r", Agent: &AgentInfo{Pid: pgrp, Started: started, Pgrp: pgrp}}); err != nil {
		t.Fatal(err)
	}
	if _, err := Start(keeperOptions(t, dir, "echo", Config{})); !errors.Is(err, ErrAgentNotGone) {
		_ = Stop(dir) // one that did start must not outlive the test
		t.Fatalf("Start = %v, want ErrAgentNotGone", err)
	}
	if !running(t, child) {
		t.Fatal("a process that is not the agent's was stopped")
	}
}

// TestSettleOtherProcess: the recorded id belongs to a live process that is not
// the agent, or run.json is of another boot. Nothing is signalled: the process
// named is this test.
func TestSettleOtherProcess(t *testing.T) {
	self, err := processStart(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	other := "1"
	if strings.Contains(self, "T") {
		other = "1999-01-01T00:00:00Z"
	}
	for name, run := range map[string]Run{
		"reused id":    {Boot: "a", Agent: &AgentInfo{Pid: os.Getpid(), Started: other, Pgrp: os.Getpid()}},
		"another boot": {Boot: "b", Agent: &AgentInfo{Pid: os.Getpid(), Started: self, Pgrp: os.Getpid()}},
		"no agent yet": {Boot: "a"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := writeRun(dir, run); err != nil {
				t.Fatal(err)
			}
			if err := settle(dir, "a"); err != nil {
				t.Fatalf("settle = %v", err)
			}
		})
	}
	// What cannot be told is not "gone".
	for name, raw := range map[string]string{
		"no start time": fmt.Sprintf(`{"v":1,"boot":"a","agent":{"pid":%d,"pgrp":%d}}`, os.Getpid(), os.Getpid()),
		"not a run":     `{"v":1,"boot":"a","ag`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(runPath(dir), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := settle(dir, "a"); err == nil {
				t.Fatal("settle called an agent it cannot check gone")
			}
		})
	}
}

// TestHeldAgentNeverRuns kills whoever holds an agent before it was released.
func TestHeldAgentNeverRuns(t *testing.T) {
	touch := filepath.Join(t.TempDir(), "ran")
	holder := exec.Command(testExe(t), argHolder)
	holder.Env = []string{"TOUCH=" + touch}
	holder.Stderr = os.Stderr
	out, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	var pid int
	if _, err := fmt.Fscan(bufio.NewReader(out), &pid); err != nil {
		t.Fatal(err)
	}
	if !running(t, pid) {
		t.Fatal("the held agent is not there")
	}
	_ = holder.Process.Kill()
	_ = holder.Wait()
	if !waitFor(func() bool { return !running(t, pid) }) {
		t.Fatal("the held agent outlived its keeper")
	}
	if exists(touch) {
		t.Fatal("the agent's program ran without being released")
	}
}

// ---- Oracle 7: Stop.

// TestIntegrationStop covers the three ways to it. When Stop returns the lock is
// free, at once, and nothing of the agent runs.
func TestIntegrationStop(t *testing.T) {
	for _, name := range []string{"over the socket", "no socket", "no common version"} {
		t.Run(name, func(t *testing.T) {
			dir := tempDir(t)
			opt := keeperOptions(t, dir, "stubborn", Config{GraceMs: 400})
			if name == "no common version" {
				opt.Exe = filepath.Join(tempDir(t), "keeper"+offers99)
				if err := os.Symlink(testExe(t), opt.Exe); err != nil {
					t.Fatal(err)
				}
			}
			h := start(t, opt)
			if s, _, err := Inspect(dir); err != nil || s != Alive {
				t.Fatalf("Inspect of a running keeper = %v, %v", s, err)
			}
			switch name {
			case "no socket":
				if err := os.Remove(h.Socket); err != nil {
					t.Fatal(err)
				}
			case "no common version":
				if _, err := Attach(dir, 0); !errors.Is(err, ErrNoProtocol) {
					t.Fatalf("Attach = %v, want ErrNoProtocol", err)
				}
				if s, _, err := Inspect(dir); err != nil || s != Alive {
					t.Fatalf("the refused attach changed the keeper: %v, %v", s, err)
				}
			}
			if err := Stop(dir); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			g, err := filelock.Acquire(filepath.Join(dir, LockName))
			if err != nil {
				t.Fatalf("the lock after Stop: %v", err)
			}
			_ = g.Release()
			if running(t, h.Run.Agent.Pid) {
				t.Fatal("the agent still runs")
			}
			s, exit, err := Inspect(dir)
			if err != nil || s != Ended || exit == nil || exit.Signal != "killed" {
				t.Fatalf("Inspect = %v, %+v, %v, want ended by SIGKILL", s, exit, err)
			}
			if err := Stop(dir); err != nil {
				t.Fatalf("Stop with nothing running: %v", err)
			}
		})
	}
}

// TestIntegrationStopReadsANewerRunFile: a later build added fields to run.json.
func TestIntegrationStopReadsANewerRunFile(t *testing.T) {
	dir := tempDir(t)
	h := startMode(t, dir, "echo", Config{})
	b, err := os.ReadFile(runPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	b = bytes.Replace(b, []byte(`{"v":1,`), []byte(`{"v":2,"later":{"x":[1]},`), 1)
	if err := os.WriteFile(runPath(dir), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(h.Socket); err != nil {
		t.Fatal(err)
	}
	if err := Stop(dir); err != nil {
		t.Fatal(err)
	}
	if running(t, h.Run.Agent.Pid) || !waitFor(func() bool { return !running(t, h.Run.Keeper.Pid) }) {
		t.Fatal("still running")
	}
}

// TestStopDoesNotSignalAStranger: the lock is held, and run.json names a process
// that did not start when it says.
func TestStopDoesNotSignalAStranger(t *testing.T) {
	boot, err := bootID()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := writeRun(dir, Run{Boot: boot, Run: "r", Keeper: KeeperInfo{Pid: os.Getpid(), Started: "7"}}); err != nil {
		t.Fatal(err)
	}
	if err := signalKeeper(dir); err == nil {
		t.Fatal("a process with another start time was signalled")
	}
	if s, _, err := Inspect(dir); err != nil || s != Gone {
		t.Fatalf("Inspect = %v, %v, want gone", s, err)
	}
}

// TestInspectAKeeperThatHasLetItsLockGo: the kernel frees a killed keeper's lock a
// moment before the process is gone, and a keeper in that moment is no keeper.
// Here the moment is made to last: run.json names a process that runs, this one,
// and the lock is held and then let go (muster #961).
func TestInspectAKeeperThatHasLetItsLockGo(t *testing.T) {
	if !supported {
		t.Skip("no keeper runs on this platform")
	}
	boot, err := bootID()
	if err != nil {
		t.Fatal(err)
	}
	started, err := processStart(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := writeRun(dir, Run{Boot: boot, Run: "r", Keeper: KeeperInfo{Pid: os.Getpid(), Started: started}}); err != nil {
		t.Fatal(err)
	}
	lock, err := filelock.Acquire(filepath.Join(dir, LockName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	if s, _, err := Inspect(dir); err != nil || s != Alive {
		t.Fatalf("Inspect of a keeper that holds its lock = %v, %v, want alive", s, err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if s, _, err := Inspect(dir); err != nil || s != Gone {
		t.Fatalf("Inspect of a keeper that has let its lock go = %v, %v, want gone", s, err)
	}
}

// ---- Oracle 9: the disk, and an agent that does not read.

// TestIntegrationJournalCannotBeWritten takes the right to create files away from
// a journal in which every record opens a segment, and gives it back.
func TestIntegrationJournalCannotBeWritten(t *testing.T) {
	if os.Getuid() == 0 {
		t.Fatal("run as a user: nothing refuses root a write")
	}
	dir, side := tempDir(t), tempDir(t)
	ledger, sayFile := filepath.Join(side, "agent"), filepath.Join(side, "say")
	startMode(t, dir, "say", Config{Segment: 1}, "LEDGER="+ledger, "SAY="+sayFile)
	cl := attach(t, dir, 0)
	send(t, cl, "before", "before")
	until(t, cl, "the first echo", outLine("before"))

	jdir := filepath.Join(dir, "journal")
	block := func(on bool) {
		t.Helper()
		mode := os.FileMode(0o700)
		if on {
			mode = 0o500
		}
		if err := os.Chmod(jdir, mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(jdir, 0o700) })
	isStatus := func(blocked bool) func(got) bool {
		return func(g got) bool { return g.K == kStatus && g.Blocked != nil && *g.Blocked == blocked }
	}

	// A line to the agent is refused, and the refusal is final.
	block(true)
	send(t, cl, "refused", "never")
	all := until(t, cl, "blocked", isStatus(true))
	if g := all[0]; g.K != kResult || g.ID != "refused" || g.Error != codeJournal {
		t.Fatalf("answer to a line that cannot be recorded = %v", all)
	}
	// The keeper notices by itself that the disk is back.
	block(false)
	until(t, cl, "unblocked", isStatus(false))

	// A line from the agent is held until it can be recorded.
	block(true)
	if err := os.WriteFile(sayFile, []byte("held one\nheld two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	until(t, cl, "blocked", isStatus(true))
	cl2 := attach(t, dir, cl.Attached.Last+1)
	// While the journal takes nothing, neither held line is sent: what was recorded
	// before is, with the news that it is blocked, and the connection then stays quiet.
	told, live := false, false
	all = until(t, cl2, "what a service is told while blocked", func(g got) bool {
		if g.K == kOut && string(g.body) != "before" {
			t.Fatalf("a line was forwarded while it could not be recorded: %v", g)
		}
		told = told || isStatus(true)(g)
		live = live || g.K == kLive
		return told && live
	})
	silent(t, cl2, 300*time.Millisecond)
	block(false)
	// Which comes first now, the news that the journal can be written or the first
	// line recorded in it, is not promised (ADR 890 § 3, muster #962).
	all = append(all, until(t, cl2, "the second held line", outLine("held two"))...)
	forwarded := slices.DeleteFunc(slices.Clone(all), func(g got) bool { return g.K != kOut })
	send(t, cl2, "after", "after")
	all = append(all, until(t, cl2, "the echo", outLine("after"))...)
	if want := "before\nheld one\nheld two\nafter\n"; string(bodies(all, kOut)) != want {
		t.Fatalf("lines = %q, want %q", bodies(all, kOut), want)
	}
	if got, _ := os.ReadFile(ledger + ".in"); string(got) != "before\nafter\n" {
		t.Fatalf("the agent read %q: a refused line must never reach it", got)
	}
	// Nothing was numbered that is not there.
	kept, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range kept.Records {
		if r.Seq != uint64(i+1) {
			t.Fatalf("record %d has number %d", i+1, r.Seq)
		}
	}
	// And every line the second connection was sent is the record of its number.
	for _, g := range forwarded {
		i := int(g.S) - 1
		if i < 0 || i >= len(kept.Records) || kept.Records[i].Kind != kOut || !bytes.Equal(kept.Records[i].Body, g.body) {
			t.Fatalf("a line was forwarded that is not recorded: %v", g)
		}
	}

	// And stop works on a disk that takes nothing.
	block(true)
	if err := Stop(dir); err != nil {
		t.Fatalf("Stop with the journal blocked: %v", err)
	}
}

// silent fails the test when the keeper sends anything within d.
func silent(t *testing.T, cl *Client, d time.Duration) {
	t.Helper()
	_ = cl.c.SetReadDeadline(time.Now().Add(d))
	defer func() { _ = cl.c.SetReadDeadline(time.Time{}) }()
	f, body, err := cl.Next()
	if err == nil {
		t.Fatalf("sent while nothing was to be: %v", got{f, body})
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("waiting for nothing: %v", err)
	}
}

// big is a line that no pipe holds, so writing it waits for the agent to read.
var big = strings.Repeat("x", 4<<20)

func waitWriting(t *testing.T, cl *Client, id string) uint64 {
	t.Helper()
	return last(until(t, cl, "the record of "+id, func(g got) bool { return g.K == kIn && g.ID == id })).S
}

// TestIntegrationStopWhileNotReading: a line is half written to an agent that
// does not read. It does not hold the stop up, and its record says it failed.
func TestIntegrationStopWhileNotReading(t *testing.T) {
	dir := tempDir(t)
	h := startMode(t, dir, "gated", Config{GraceMs: 1000}, "GATE="+filepath.Join(dir, "never"))
	cl := attach(t, dir, 0)
	send(t, cl, "stuck", big)
	seq := waitWriting(t, cl, "stuck")
	send(t, cl, "waits", "waits")
	if err := cl.Stop(0); err != nil {
		t.Fatal(err)
	}
	begun := time.Now()
	all := until(t, cl, "goodbye", kind(kBye))
	if d := time.Since(begun); d > 8*time.Second {
		t.Errorf("the stop took %v", d)
	}
	var failed, refused, exited bool
	for _, g := range all {
		failed = failed || (g.K == kFail && g.Of == seq && g.Error != "")
		refused = refused || (g.K == kResult && g.ID == "waits" && g.Error == "closed")
		exited = exited || (g.K == kExit && g.Signal == "terminated")
	}
	if !failed || !refused || !exited {
		t.Fatalf("fail %v, refusal %v, exit %v in %v", failed, refused, exited, all)
	}
	if running(t, h.Run.Agent.Pid) {
		t.Fatal("the agent still runs")
	}
}

// ---- Oracles 10 and 11: handover.

func TestIntegrationHandover(t *testing.T) {
	dir := tempDir(t)
	h := startMode(t, dir, "echo", Config{})
	first := attach(t, dir, 0)

	raw := func(f *Frame) (net.Conn, *bufio.Reader) {
		t.Helper()
		c, err := net.Dial("unix", h.Socket)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		r := bufio.NewReader(c)
		if g, _, _, err := readFrame(r); err != nil || g.K != kHello {
			t.Fatalf("hello = %+v, %v", g, err)
		}
		if f != nil {
			if err := writeFrame(c, *f, nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		return c, r
	}
	raw(nil) // connects and never says anything
	for _, bad := range []struct {
		f    Frame
		want string
	}{
		{Frame{K: kAttach, Protocol: 99}, byeBadMessage},
		{Frame{K: kAttach, Protocol: 1, From: 1 << 40}, byeBadCursor},
		{Frame{K: kStop}, byeBadMessage},
		{Frame{K: kSend, ID: "x"}, byeBadMessage},
	} {
		_, r := raw(&bad.f)
		if g, _, _, err := readFrame(r); err != nil || g.K != kBye || g.Reason != bad.want {
			t.Errorf("answer to %+v = %+v, %v, want bye %s", bad.f, g, err, bad.want)
		}
	}
	send(t, first, "one", "one")
	until(t, first, "the first one's echo", outLine("one"))

	second := attach(t, dir, first.Attached.Last+1)
	if bye := last(until(t, first, "goodbye", kind(kBye))); bye.Reason != byeReplaced {
		t.Fatalf("goodbye = %v", bye)
	}
	send(t, second, "two", "two")
	until(t, second, "the second one's echo", outLine("two"))
}

// TestIntegrationSlowService: a service that sends and never reads holds up
// neither the agent nor the next service.
func TestIntegrationSlowService(t *testing.T) {
	dir := tempDir(t)
	startMode(t, dir, "echo", Config{})
	slow := attach(t, dir, 0)
	send(t, slow, "go", "go 2000")
	for i := 0; i < 8; i++ {
		send(t, slow, fmt.Sprint("big", i), big)
	}
	time.Sleep(time.Second)
	next := attach(t, dir, 0)
	until(t, next, "the end of the turn", outLine("done"))
}

// TestIntegrationCutOff replaces a service that is sending as fast as it can, many
// times. What `attached` says is final: a line of the old service is in the
// journal up to `last`, or it is nowhere, however far it had come.
func TestIntegrationCutOff(t *testing.T) {
	dir := tempDir(t)
	startMode(t, dir, "echo", Config{})
	type cut struct{ last uint64 }
	cuts := map[string]cut{}
	cl := attach(t, dir, 0)
	for round := 0; round < 60; round++ {
		who := fmt.Sprintf("r%d-", round)
		sending := make(chan struct{})
		go func(cl *Client) {
			defer close(sending)
			for i := 0; ; i++ {
				if cl.Send(fmt.Sprint(who, i), []byte("x"), nil, nil) != nil {
					return
				}
			}
		}(cl)
		go func(cl *Client) {
			for {
				if _, _, err := cl.Next(); err != nil {
					return
				}
			}
		}(cl)
		time.Sleep(time.Duration(round%7) * time.Millisecond)
		next := attach(t, dir, cl.Attached.Last+1)
		cuts[who] = cut{next.Attached.Last}
		<-sending
		cl = next
	}
	send(t, cl, "end", "end")
	until(t, cl, "the end", outLine("end"))
	kept, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	sent := 0
	for _, r := range kept.Records {
		who, _, ok := strings.Cut(r.Head.ID, "-")
		if r.Kind != kIn || !ok {
			continue
		}
		sent++
		if c := cuts[who+"-"]; r.Seq > c.last {
			t.Fatalf("line %s was recorded as %d, after the cut-off at %d said it never would be", r.Head.ID, r.Seq, c.last)
		}
	}
	if sent < 60 {
		t.Fatalf("only %d lines were sent; nothing is proved", sent)
	}
}

// TestIntegrationWaiting: the service is replaced while the agent does not read,
// with one line being written and two waiting.
func TestIntegrationWaiting(t *testing.T) {
	dir, side := tempDir(t), tempDir(t)
	gate, ledger := filepath.Join(side, "gate"), filepath.Join(side, "agent")
	startMode(t, dir, "gated", Config{MaxWaiting: 2}, "GATE="+gate, "LEDGER="+ledger)
	cl := attach(t, dir, 0)
	send(t, cl, "w1", big)
	w1 := waitWriting(t, cl, "w1")
	for _, id := range []string{"w2", "w3", "w4"} {
		send(t, cl, id, big)
	}
	if g := last(until(t, cl, "a refusal", kind(kResult))); g.ID != "w4" || g.Error != "busy" {
		t.Fatalf("refusal = %v, want w4 busy: the keeper has read all three", g)
	}
	_ = cl.Close()

	cl2 := attach(t, dir, w1+1)
	if cl2.Attached.Writing == nil || *cl2.Attached.Writing != w1 || cl2.Attached.Last != w1 {
		t.Fatalf("attached = %+v, want writing %d", cl2.Attached, w1)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	until(t, cl2, "sent for the first", func(g got) bool { return g.K == kSent && g.Of == w1 })
	send(t, cl2, "w5", "w5")
	until(t, cl2, "the echo of the next", outLine("w5"))
	if got, err := os.ReadFile(ledger + ".in"); err != nil || string(got) != big+"\nw5\n" {
		t.Fatalf("the agent read %d bytes, %v; want the first line and the new one", len(got), err)
	}
	for _, id := range []string{"w2", "w3", "w4"} {
		if at := whereOnDisk(t, dir, `"`+id+`"`); at != nil {
			t.Fatalf("%s is in %v", id, at)
		}
	}
}

// TestIntegrationWaitingBytes: the waiting lines together hold no more than one
// line may.
func TestIntegrationWaitingBytes(t *testing.T) {
	dir := tempDir(t)
	startMode(t, dir, "gated", Config{MaxLine: 6 << 20, GraceMs: 200}, "GATE="+filepath.Join(dir, "never"))
	cl := attach(t, dir, 0)
	send(t, cl, "w1", big)
	waitWriting(t, cl, "w1")
	send(t, cl, "w2", big)
	send(t, cl, "w3", big)
	if g := last(until(t, cl, "a refusal", kind(kResult))); g.ID != "w3" || g.Error != "busy" {
		t.Fatalf("refusal = %v, want w3 busy", g)
	}
}

// ---- Starting.

// TestIntegrationWhereTheAgentRuns: the agent gets its folder and its environment
// and nothing of the service's; the keeper is in "/" and has neither.
func TestIntegrationWhereTheAgentRuns(t *testing.T) {
	t.Setenv("SERVICE_ONLY", "must not be inherited")
	dir, work := tempDir(t), tempDir(t)
	work, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	opt := keeperOptions(t, dir, "", Config{})
	opt.Argv = []string{"/bin/sh", "-c", `pwd; /usr/bin/env; ps -o command= -p "$PPID"; trap - PIPE; echo end; cat`}
	opt.Env = []string{"PATH=/usr/bin:/bin", "ONLY=this"}
	opt.WorkDir = work
	h := start(t, opt)
	text := string(bodies(until(t, attach(t, dir, 0), "the end of the report", outLine("end")), kOut))
	if !strings.HasPrefix(text, work+"\n") {
		t.Errorf("the agent runs in %q, want %q", strings.SplitN(text, "\n", 2)[0], work)
	}
	if !strings.Contains(text, "\nONLY=this\n") || strings.Contains(text, "SERVICE_ONLY") {
		t.Errorf("the agent's environment: %s", text)
	}
	if !strings.Contains(text, KeeperArg) {
		t.Errorf("the agent's parent is not the keeper: %s", text)
	}
	if exists("/proc/self/environ") {
		env, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", h.Run.Keeper.Pid))
		if err != nil || bytes.Contains(env, []byte("SERVICE_ONLY")) {
			t.Errorf("the keeper's environment = %q, %v", env, err)
		}
		if cwd, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", h.Run.Keeper.Pid)); err != nil || cwd != "/" {
			t.Errorf("the keeper runs in %q, %v", cwd, err)
		}
		status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", h.Run.Agent.Pid))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(status), "\n") {
			if v, ok := strings.CutPrefix(line, "SigIgn:"); ok && strings.Trim(v, "\t 0") != "" {
				t.Errorf("the agent inherited ignored signals: %s", line)
			}
		}
	}

	opt = keeperOptions(t, tempDir(t), "echo", Config{})
	opt.WorkDir = "relative"
	if _, err := Start(opt); !errors.Is(err, ErrStart) {
		t.Errorf("a relative folder: %v", err)
	}
	opt = keeperOptions(t, tempDir(t), "echo", Config{})
	opt.WorkDir = filepath.Join(work, "missing")
	h = start(t, opt)
	all := until(t, attach(t, h.Dir, 0), "goodbye", kind(kBye))
	if !strings.Contains(fmt.Sprint(all), `"code":127`) {
		t.Errorf("a folder that is not there: %v", all)
	}
}

// TestIntegrationSlice: the keeper is placed when it can be, and started once
// more without the slice when placing it fails. A refusal is not a failed
// placement.
func TestIntegrationSlice(t *testing.T) {
	needSockets(t)
	for name, mode := range map[string]slicetest.Mode{"placed": slicetest.OK, "refused": slicetest.LateRefuse} {
		t.Run(name, func(t *testing.T) {
			stub := slicetest.New(t, mode)
			slice := sessionslice.New("muster-test.slice", sessionslice.WithGOOS("linux"), sessionslice.WithSystemdRun(stub.Path))
			if err := slice.Check(t.Context()); err != nil {
				t.Fatal(err)
			}
			dir := tempDir(t)
			opt := keeperOptions(t, dir, "echo", Config{})
			opt.Slice = slice
			start(t, opt)
			if got := stub.Starts(); len(got) != 1 || !strings.Contains(got[0], KeeperArg) {
				t.Fatalf("starts through the slice = %q", got)
			}
			cl := attach(t, dir, 0)
			send(t, cl, "x", "x")
			until(t, cl, "the echo", outLine("x"))

			opt.Socket = testSocket(t)
			if _, err := Start(opt); !errors.Is(err, ErrHeld) {
				t.Fatalf("second Start = %v, want ErrHeld", err)
			}
		})
	}
	if os.Getenv(slicetest.RealGate) != "1" {
		return // this host's own user manager is used only when asked for
	}
	t.Run("for real", func(t *testing.T) {
		name := slicetest.Real(t)
		slice := sessionslice.New(name)
		if err := slice.Check(t.Context()); err != nil {
			t.Fatal(err)
		}
		opt := keeperOptions(t, tempDir(t), "echo", Config{})
		opt.Slice = slice
		h := start(t, opt)
		for _, pid := range []int{h.Run.Keeper.Pid, h.Run.Agent.Pid} {
			if group := slicetest.GroupOf(t, fmt.Sprint(pid)); !strings.Contains(group, name) {
				t.Errorf("process %d is in %s, want the slice %s", pid, group, name)
			}
		}
	})
}

// TestIntegrationDirectoryDeleted: the session's directory is deleted under a
// running keeper. Once the agent has ended there is nowhere the exit can ever be
// recorded and no way to reach the keeper, so it ends instead of trying for ever.
func TestIntegrationDirectoryDeleted(t *testing.T) {
	needSockets(t)
	dir := tempDir(t)
	h, err := Start(keeperOptions(t, dir, "echo", Config{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // Stop finds a keeper by its directory
		_ = syscall.Kill(h.Run.Keeper.Pid, syscall.SIGKILL)
		endGroup(h.Run.Agent.Pgrp, 0)
	})
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(h.Run.Agent.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if !waitFor(func() bool { return !running(t, h.Run.Keeper.Pid) }) {
		t.Fatal("the keeper is still running, with no agent and no directory")
	}
}

func TestIntegrationRefusals(t *testing.T) {
	needSockets(t)
	opt := keeperOptions(t, tempDir(t), "echo", Config{})
	opt.Socket = "/" + strings.Repeat("s", socketPathMax)
	if _, err := Start(opt); !errors.Is(err, ErrSocketTooLong) {
		t.Errorf("a long socket path: %v", err)
	}
	opt = keeperOptions(t, tempDir(t), "echo", Config{})
	if err := os.Chmod(filepath.Dir(opt.Socket), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Start(opt); !errors.Is(err, ErrStart) {
		t.Errorf("a socket folder others can enter: %v", err)
	}

	// A journal of a later version: refused, and not a byte changed.
	dir := tempDir(t)
	jdir := filepath.Join(dir, "journal")
	files := map[string]string{
		"0000000000000001.j": segmentHeader + `{"k":"out","s":1,"t":"t"}` + "\n",
		"0000000000000002.j": `{"journal":2}` + "\n" + `{"k":"out","s":2` + "\n",
		".tmp-left":          "x",
	}
	if err := os.Mkdir(jdir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(jdir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Start(keeperOptions(t, dir, "echo", Config{})); !errors.Is(err, ErrJournalNewer) {
		t.Fatalf("Start on a newer journal = %v", err)
	}
	if _, err := OpenJournal(dir); !errors.Is(err, ErrJournalNewer) {
		t.Errorf("OpenJournal on a newer journal = %v", err)
	}
	for name, content := range files {
		if b, err := os.ReadFile(filepath.Join(jdir, name)); err != nil || string(b) != content {
			t.Errorf("%s was changed to %q, %v", name, b, err)
		}
	}
	if err := Stop(dir); err != nil {
		t.Errorf("Stop: %v", err)
	}
}
