package sandbox

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// The label on a real macOS: what label.go's rule stands on, with real processes.

// needLabel checks that this machine can confine at all; a test run inside a sandbox
// cannot. The workflow takes a skip for a failure.
func needLabel(t *testing.T) {
	t.Helper()
	if sup, why := HostSupport(); sup == nil {
		t.Skip("this host cannot confine a process: " + why)
	}
	if err := CheckLabel(); err != nil {
		t.Fatal(err)
	}
}

// inside is a program under a session's profile, with a folder it may write in. An
// empty label leaves the session's rules out.
func inside(t *testing.T, label string, argv ...string) *exec.Cmd {
	t.Helper()
	dir := ResolvePath(t.TempDir())
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	plan := &Plan{Read: append([]string{dir, ResolvePath(filepath.Dir(self))}, SystemReadRoots...), Write: []string{dir}}
	if label != "" {
		plan.Session = &SessionRules{Label: label, PreferenceDomain: "com.example.own"}
	}
	argv, err = plan.WrapInline(argv)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	return cmd
}

func self(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return ResolvePath(exe)
}

// begin starts cmd and ends it with the test.
func begin(t *testing.T, cmd *exec.Cmd) int {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd.Process.Pid
}

func within(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for begun := time.Now(); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Since(begun) > 10*time.Second {
			t.Fatalf("not reached: %s", what)
		}
	}
}

// carries are the processes that carry the label and run.
func carries(t *testing.T, label string) (pids []int) {
	t.Helper()
	table := &darwinTable{}
	ids, _, err := table.list()
	if err != nil {
		t.Fatal(err)
	}
	for _, pid := range ids {
		if pid != 0 && table.ask(pid, label) == labelled {
			pids = append(pids, pid)
		}
	}
	return pids
}

func runs(pid int) bool {
	is, ok := (&darwinTable{}).look(pid)
	return ok && !is.zombie && !is.exiting
}

func mustEnd(t *testing.T, label string) time.Duration {
	t.Helper()
	begun := time.Now()
	if clear, err := EndLabelled(label); err != nil || !clear {
		t.Fatalf("clear %v, %v; these carry the label: %v", clear, err, carries(t, label))
	}
	if left := carries(t, label); len(left) != 0 {
		t.Fatalf("clear, and these carry the label: %v", left)
	}
	return time.Since(begun)
}

// detached has a confined process start a program that then has no tie to it, and
// ignores SIGTERM.
func detached(t *testing.T, label string, argv ...string) int {
	t.Helper()
	out, err := inside(t, label, append([]string{self(t), "__detach"}, argv...)...).CombinedOutput()
	pid, errPid := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || errPid != nil {
		t.Fatalf("the detached process did not start: %v, %q", err, out)
	}
	t.Cleanup(func() {
		if (&darwinTable{}).ask(pid, label) == labelled {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return pid
}

func TestCheckLabel(t *testing.T) {
	needLabel(t)
	if err := checkLabel(); err != nil { // and not the answer that was kept
		t.Fatal(err)
	}
}

// muster #1054: a confined process cannot signal one outside its sandbox, on either
// network posture, and can still end a child it started inside that sandbox.
func TestProfile_DeniesSignalOutsideAndAllowsAChildInside(t *testing.T) {
	needLabel(t)
	outside := exec.Command("/bin/sleep", "300")
	if err := outside.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = outside.Process.Kill(); _ = outside.Wait() })
	pid := strconv.Itoa(outside.Process.Pid)

	for _, network := range []fleet.SandboxNetwork{fleet.SandboxNetworkOpen, fleet.SandboxNetworkClosed} {
		t.Run(string(network), func(t *testing.T) {
			dir := ResolvePath(t.TempDir())
			selfExe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			plan := &Plan{
				Network: network,
				Read:    append([]string{dir, ResolvePath(filepath.Dir(selfExe))}, SystemReadRoots...),
				Write:   []string{dir},
			}
			run := func(argv ...string) (string, error) {
				argv, err := plan.WrapInline(argv)
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(argv[0], argv[1:]...)
				cmd.Dir = dir
				out, err := cmd.CombinedOutput()
				return string(out), err
			}

			out, err := run("/bin/kill", pid)
			if err == nil {
				t.Errorf("/bin/kill %s from inside the %s sandbox succeeded: %q", pid, network, out)
			} else if !strings.Contains(strings.ToLower(out), "not permitted") {
				t.Errorf("/bin/kill %s failed without the sandbox's refusal: %v, %q", pid, err, out)
			}
			if err := syscall.Kill(outside.Process.Pid, 0); err != nil {
				t.Fatalf("the process outside the sandbox was ended: %v", err)
			}

			out, err = run("/bin/sh", "-c", `sleep 60 & p=$!; /bin/kill -TERM "$p" || exit 2; wait "$p"; [ $? -ne 0 ]`)
			if err != nil {
				t.Errorf("a confined process could not end its own child: %v, %q", err, out)
			}
		})
	}
}

func TestEndLabelled_WhatDetachedItself(t *testing.T) {
	needLabel(t)
	label := NewLabel()
	pid := detached(t, label, "/bin/sleep", "300")
	if got := carries(t, label); len(got) != 1 || got[0] != pid {
		t.Fatalf("the label is on %v, want %d", got, pid)
	}
	t.Logf("cleared in %s", mustEnd(t, label))
	if runs(pid) {
		t.Error("it still runs")
	}
	t.Logf("nothing to clear: %s", mustEnd(t, label))
}

// R2: a process that ended and is never collected is somewhere on many machines. It
// must not keep every seat back.
func TestEndLabelled_AnUnrelatedZombie(t *testing.T) {
	needLabel(t)
	unrelated := exec.Command("/usr/bin/true")
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unrelated.Wait() })
	zombie := func() bool { is, ok := (&darwinTable{}).look(unrelated.Process.Pid); return ok && is.zombie }
	within(t, "a zombie", zombie)
	label := NewLabel()
	pid := detached(t, label, "/bin/sleep", "300")
	took := mustEnd(t, label)
	if !zombie() || runs(pid) {
		t.Fatal("the case was not made, or the process still runs")
	}
	if took > labelTerm+labelKill/2 {
		t.Errorf("it took %s", took)
	}
}

// hops is a chain that writes the id of each of its processes, in order.
type hops struct {
	mu    sync.Mutex
	ids   []int
	ended chan struct{}
}

func (h *hops) read() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.ids)
}

func startHops(t *testing.T) *hops {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/usr/bin/perl", "-e",
		`use POSIX; my $end = time + 8; while (time < $end) { syswrite(STDOUT, "$$\n"); my $p = fork; POSIX::_exit(0) if $p; }`)
	cmd.Stdout = w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	go func() { _ = cmd.Wait() }()
	h := &hops{ended: make(chan struct{})}
	go func() {
		defer close(h.ended)
		defer r.Close()
		for lines := bufio.NewScanner(r); lines.Scan(); {
			pid, _ := strconv.Atoi(lines.Text())
			h.mu.Lock()
			h.ids = append(h.ids, pid)
			h.mu.Unlock()
		}
	}()
	return h
}

// What label.go says of the list: a process that runs when it is made is in it. Each
// process of a chain writes its id before it starts the next one. So a list made after the
// k-th id was read has the k-th process or a later one, unless the list lost the one that
// ended while it was made. kern.proc.all does, about once in ten thousand looks, so a list
// made with it fails this test nearly always and not always (15 of 16 runs).
func TestEndLabelled_TheListLosesNoProcess(t *testing.T) {
	var chains [4]*hops
	for i := range chains {
		chains[i] = startHops(t)
	}
	type made struct {
		before, after [len(chains)]int // how many ids of each had been read
		ids           []int
	}
	var lists []made
	cut := 0
	table := &darwinTable{}
	for begun := time.Now(); time.Since(begun) < 6*time.Second; time.Sleep(100 * time.Microsecond) {
		var l made
		for i, h := range chains {
			l.before[i] = h.read()
		}
		ids, whole, err := table.list()
		if err != nil {
			t.Fatal(err)
		}
		if !whole {
			cut++
			continue
		}
		l.ids = ids
		for i, h := range chains {
			l.after[i] = h.read()
		}
		lists = append(lists, l)
	}

	judged, lost := 0, 0
	for i, h := range chains {
		<-h.ended
		place := map[int]int{}
		for n, pid := range h.ids {
			place[pid] = n + 1
		}
		for _, l := range lists {
			if l.before[i] == 0 || l.after[i] >= len(h.ids) {
				continue // the chain may not have been running all the while
			}
			judged++
			last := 0
			for _, pid := range l.ids {
				last = max(last, place[pid])
			}
			if last < l.before[i] {
				lost++
			}
		}
	}
	t.Logf("%d lists and %d cut short; %d times a chain was looked for, %d times its running process was missing", len(lists), cut, judged, lost)
	if lost > 0 {
		t.Error("a list lacks a process that ran when it was made")
	}
	if judged < 1000 {
		t.Error("that is too few to say anything")
	}
}

// A process outside every session never reads as labelled, also not while it ends.
func TestLabel_AnUnrelatedProcessThatEnds(t *testing.T) {
	needLabel(t)
	label, table := NewLabel(), &darwinTable{} // nothing carries it
	asked := 0
	for range 300 {
		cmd := exec.Command("/usr/bin/true")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		ended := make(chan struct{})
		go func() { _ = cmd.Wait(); close(ended) }()
		for over := false; !over; asked++ {
			select {
			case <-ended:
				over = true
			default:
			}
			if table.ask(cmd.Process.Pid, label) == labelled {
				t.Fatalf("after %d questions one reads as labelled", asked)
			}
		}
	}
	t.Logf("asked %d times", asked)
}

// chain forks and leaves without a pause: each process starts the next one and ends.
const chain = `use POSIX; my $end = time + 6; POSIX::setsid(); while (time < $end) { my $p = fork; POSIX::_exit(0) if $p; }`

func TestEndLabelled_ChainsThatForkAndLeave(t *testing.T) {
	needLabel(t)
	const rounds = 40
	for name, chains := range map[string]int{"one chain": 1, "four chains": 4} {
		t.Run(name, func(t *testing.T) {
			notShown := 0
			var slowest time.Duration
			for range rounds {
				label := NewLabel()
				script := strings.Repeat("/usr/bin/perl -e '"+chain+"' & ", chains) + "wait"
				cmd := inside(t, label, "/bin/sh", "-c", script)
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				collected := make(chan struct{})
				go func() { _ = cmd.Wait(); close(collected) }()
				// The chains run: two processes in a row that are not the shell's.
				seen := map[int]bool{}
				within(t, "the chain hops", func() bool {
					for _, pid := range carries(t, label) {
						seen[pid] = true
					}
					return len(seen) > 5*chains
				})
				begun := time.Now()
				clear, err := EndLabelled(label)
				if err != nil {
					t.Fatal(err)
				}
				slowest = max(slowest, time.Since(begun))
				if !clear {
					notShown++
					time.Sleep(7 * time.Second) // the chain ends by itself
					continue
				}
				for looked := time.Now(); time.Since(looked) < 150*time.Millisecond; {
					if left := carries(t, label); len(left) != 0 {
						t.Fatalf("clear was said while these ran: %v", left)
					}
				}
				<-collected
			}
			t.Logf("%d rounds, %d not shown clear, the slowest took %s", rounds, notShown, slowest)
			if notShown > rounds/10 {
				t.Errorf("%d of %d were not shown clear", notShown, rounds)
			}
		})
	}
}

// A process whose main thread has ended works on in another, and is stopped like any.
func TestEndLabelled_AProcessWhoseMainThreadEnded(t *testing.T) {
	needLabel(t)
	label := NewLabel()
	cmd := inside(t, label, self(t), "__headless")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	pid := begin(t, cmd)
	// It leaves at once if its main thread did not end.
	time.Sleep(500 * time.Millisecond)
	if _, err := io.ReadFull(out, make([]byte, 30)); err != nil || !runs(pid) {
		t.Fatalf("it does not work on without its main thread, so the case is not made: %v", err)
	}
	if got := carries(t, label); len(got) != 1 || got[0] != pid {
		t.Fatalf("the label is on %v, want %d", got, pid)
	}
	mustEnd(t, label)
	if runs(pid) {
		t.Error("it still runs")
	}
}

func TestEndLabelled_TouchesNoOther(t *testing.T) {
	needLabel(t)
	mine, other := NewLabel(), NewLabel()
	others := map[string]int{
		"another session":     detached(t, other, "/bin/sleep", "300"),
		"an unconfined one":   begin(t, exec.Command("/bin/sleep", "300")),
		"one under a profile": begin(t, inside(t, "", "/bin/sleep", "300")),
	}
	within(t, "the profile is applied", func() bool { return mayLookUp(others["one under a profile"], labelNobody) == 0 })
	pid := detached(t, mine, "/bin/sleep", "300")
	for name, pid := range others {
		KillLabelled(pid, mine)
		if (&darwinTable{}).ask(pid, mine) != notLabelled {
			t.Errorf("%s reads as this session's", name)
		}
	}
	mustEnd(t, mine)
	if runs(pid) {
		t.Error("the session's own process still runs")
	}
	for name, pid := range others {
		if !runs(pid) {
			t.Errorf("%s was stopped", name)
		}
	}
	KillLabelled(others["another session"], other)
	within(t, "the named process is killed", func() bool { return !runs(others["another session"]) })
}

// Nothing a session can do takes the label off a process, or starts one without it.
func TestLabel_CannotBeLeft(t *testing.T) {
	needLabel(t)
	job := "muster.test." + strings.TrimPrefix(NewLabel(), labelPrefix)
	t.Cleanup(func() { _ = exec.Command("/bin/launchctl", "remove", job).Run() })
	for name, command := range map[string]string{
		"another profile":                      `/usr/bin/sandbox-exec -p "(version 1)(allow default)" /usr/bin/true`,
		"a program that runs as another user":  `/bin/ps -p 1`,
		"another program of another user":      `/usr/bin/top -l 1 -n 1`,
		"a job the system starts for a caller": `/bin/launchctl submit -l ` + job + ` -- /bin/sleep 300 && /bin/launchctl list ` + job,
	} {
		script := command + ` >/dev/null && echo DO""NE`
		if out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput(); err != nil || !strings.Contains(string(out), "DONE") {
			t.Errorf("%s: it does not work outside either, so this proves nothing: %v, %s", name, err, out)
		}
		_ = exec.Command("/bin/launchctl", "remove", job).Run()
		out, _ := inside(t, NewLabel(), "/bin/sh", "-c", script).CombinedOutput()
		if bytes.Contains(out, []byte("DONE")) {
			t.Errorf("%s: a session can: %s", name, out)
		}
	}
	// And what it does start has the label.
	label := NewLabel()
	pid := begin(t, inside(t, label, "/bin/sh", "-c", "/bin/sleep 300 & wait"))
	within(t, "the shell and its child carry the label", func() bool { return len(carries(t, label)) == 2 })
	mustEnd(t, label)
	if runs(pid) {
		t.Error("the shell still runs")
	}
}
