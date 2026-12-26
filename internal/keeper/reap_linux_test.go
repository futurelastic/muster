package keeper

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The keeper as the reaper of its agent's tree (muster #917), with real processes.

func init() {
	if os.Getenv("HEADLESS") == "1" {
		runtime.LockOSThread() // main then runs on the main thread, and can end it
		// Not RawSyscall: Go has to know that this thread does not come back.
		endMainThread = func() { _, _, _ = syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0) }
	}
}

func seeNothing() { listTree = func() ([]member, error) { return nil, nil } }

// scattered starts a reaping keeper whose agent has a process, and a child of it, that
// left its group and its session. Both ignore SIGTERM. go ends the agent.
func scattered(t *testing.T, dir, exe string, env ...string) (h *Handle, pids []int, end func()) {
	t.Helper()
	notes := tempDir(t)
	file, gate := filepath.Join(notes, "pid"), filepath.Join(notes, "gate")
	opt := keeperOptions(t, dir, "scatters", Config{}, append(env, "PIDFILE="+file, "GATE="+gate)...)
	opt.Reap, opt.Exe = true, exe
	h = start(t, opt)
	if !waitFor(func() bool { return exists(file) }) {
		t.Fatal("the agent started nothing")
	}
	pids = []int{readPid(t, file), readPid(t, file+".child")}
	for _, pid := range pids {
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
		st, err := readStat(pid)
		if err != nil || st.pgrp == h.Run.Agent.Pgrp {
			t.Fatalf("process %d is not out of the agent's group: %+v, %v", pid, st, err)
		}
	}
	return h, pids, func() {
		if err := os.WriteFile(gate, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func ended(t *testing.T, dir string) Run {
	t.Helper()
	if free, err := waitLockFree(dir, 15*time.Second); err != nil || !free {
		t.Fatalf("the keeper did not end: %v", err)
	}
	run, err := readRun(dir)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func cleared(t *testing.T, dir string) bool {
	t.Helper()
	ok, err := Cleared(dir)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// An agent leaves nothing, whether it ends by itself or is stopped.
func TestReapLeavesNothing(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		name := "it ends by itself"
		if stopped {
			name = "it is stopped"
		}
		t.Run(name, func(t *testing.T) {
			dir := tempDir(t)
			h, pids, end := scattered(t, dir, "")
			if h.Run.Tree != "" || cleared(t, dir) {
				t.Errorf("while the agent runs the tree reads %q", h.Run.Tree)
			}
			if stopped {
				if err := Stop(dir); err != nil {
					t.Fatal(err)
				}
			} else {
				cl := attach(t, dir, 0)
				end()
				exit := last(until(t, cl, "the exit", kind(kExit)))
				if exit.Code == nil || *exit.Code != 3 {
					t.Errorf("the exit reads %v", exit)
				}
				for _, pid := range pids { // the record comes after the tree has ended
					if running(t, pid) {
						t.Errorf("process %d ran when the exit was recorded", pid)
					}
				}
			}
			run := ended(t, dir)
			for _, pid := range pids {
				if running(t, pid) {
					t.Errorf("process %d still runs", pid)
				}
			}
			if run.Tree != treeClear || run.Exit == nil || !cleared(t, dir) {
				t.Errorf("run.json says %+v", run)
			}
		})
	}
}

// headless waits until the process reads as ended while a thread of it still runs, and
// returns a function that says whether one does.
func headless(t *testing.T, pid int) (runs func() bool) {
	t.Helper()
	runs = func() bool {
		tasks, _ := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
		return len(tasks) > 1
	}
	if !waitFor(func() bool { st, err := readStat(pid); return err == nil && st.state == "Z" }) || !runs() {
		t.Fatalf("process %d did not end its main thread alone, so the case is not made", pid)
	}
	return runs
}

// A process whose main thread has ended is stopped like any other: its state says that
// it ended, and its other threads run on.
func TestReapStopsWhatEndedItsMainThread(t *testing.T) {
	dir := tempDir(t)
	_, pids, _ := scattered(t, dir, "", "HEADLESS=1")
	var runs []func() bool
	for _, pid := range pids {
		runs = append(runs, headless(t, pid))
	}
	if err := Stop(dir); err != nil {
		t.Fatal(err)
	}
	run := ended(t, dir)
	for i, pid := range pids {
		if runs[i]() {
			t.Errorf("process %d still runs", pid)
		}
	}
	if run.Tree != treeClear || !cleared(t, dir) {
		t.Errorf("run.json says %+v", run)
	}
}

// So is the agent itself, also when it ignores SIGTERM.
func TestReapStopsAnAgentThatEndedItsMainThread(t *testing.T) {
	dir, file := tempDir(t), filepath.Join(tempDir(t), "pid")
	opt := keeperOptions(t, dir, "stubborn", Config{GraceMs: 500}, "HEADLESS=1", "PIDFILE="+file)
	opt.Reap = true
	h := start(t, opt)
	runs := headless(t, h.Run.Agent.Pid)
	t.Cleanup(func() { _ = syscall.Kill(h.Run.Agent.Pid, syscall.SIGKILL) })
	if err := Stop(dir); err != nil {
		t.Error(err)
	}
	if runs() || !cleared(t, dir) {
		t.Errorf("the agent runs: %v", runs())
	}
}

// Where the keeper cannot see what it has below it, it stops nothing, and the kernel
// still says that something is left.
func TestReapThatSeesNothingClaimsNothing(t *testing.T) {
	exe := filepath.Join(tempDir(t), "keeper"+seesNothing)
	if err := os.Symlink(testExe(t), exe); err != nil {
		t.Fatal(err)
	}
	dir := tempDir(t)
	_, pids, end := scattered(t, dir, exe)
	cl := attach(t, dir, 0)
	end()
	until(t, cl, "the exit", kind(kExit))
	run := ended(t, dir)
	if !running(t, pids[0]) {
		t.Fatal("the process ended, so the case is not made")
	}
	if run.Exit == nil || run.Tree != "" || cleared(t, dir) {
		t.Errorf("run.json says %+v", run)
	}
}

// After a keeper that died, no later one in that directory and boot says "clear".
func TestReapAfterADeadKeeperStaysLost(t *testing.T) {
	dir := tempDir(t)
	h, pids, _ := scattered(t, dir, "")
	killKeeper(t, h)
	if !running(t, pids[0]) {
		t.Fatal("the process ended with the keeper, so the case is not made")
	}
	if cleared(t, dir) {
		t.Error("a killed keeper reads as clear")
	}
	for range 2 {
		opt := keeperOptions(t, dir, "echo", Config{})
		opt.Reap = true
		if h = start(t, opt); h.Run.Tree != treeLost {
			t.Errorf("the next run starts with %q", h.Run.Tree)
		}
		if err := Stop(dir); err != nil {
			t.Fatal(err)
		}
		if run := ended(t, dir); run.Tree != treeLost || run.Exit == nil || cleared(t, dir) {
			t.Errorf("the next run ended with %+v", run)
		}
	}
	// In another boot nothing of it can run.
	run, err := readRun(dir)
	if err != nil {
		t.Fatal(err)
	}
	run.Boot = "another"
	if err := writeRun(dir, run); err != nil {
		t.Fatal(err)
	}
	if !cleared(t, dir) {
		t.Error("a run of another boot is not clear")
	}
	opt := keeperOptions(t, dir, "echo", Config{})
	opt.Reap = true
	start(t, opt)
	if err := Stop(dir); err != nil {
		t.Fatal(err)
	}
	if !cleared(t, dir) {
		t.Error("a run after another boot's is not clear")
	}
}

// The keeper End starts to settle a dead one is no reaper, and shows nothing.
func TestReapIsNotShownByEnd(t *testing.T) {
	dir := tempDir(t)
	h, pids, _ := scattered(t, dir, "")
	killKeeper(t, h)
	if err := End(dir, h.Socket, ""); err != nil {
		t.Fatal(err)
	}
	if !running(t, pids[0]) {
		t.Fatal("the process ended, so the case is not made")
	}
	if cleared(t, dir) {
		t.Error("the directory reads as clear")
	}
}

// A keeper that was not asked to reap says nothing of the tree, not even while it has
// no agent yet: its run.json has the names it always had and no other.
func TestReapIsOnlyOnRequest(t *testing.T) {
	dir := tempDir(t)
	startMode(t, dir, "echo", Config{})
	if err := Stop(dir); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(runPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	run := ended(t, dir)
	if err := writeRun(dir, Run{Boot: run.Boot, Run: run.Run, Socket: run.Socket, Keeper: run.Keeper, Agent: run.Agent, Exit: run.Exit}); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(runPath(dir)); string(again) != string(raw) || strings.Contains(string(raw), "tree") {
		t.Errorf("run.json is %s", raw)
	}
	if cleared(t, dir) {
		t.Error("it reads as clear")
	}
	run.Agent, run.Exit = nil, nil
	if err := writeRun(dir, run); err != nil {
		t.Fatal(err)
	}
	if cleared(t, dir) {
		t.Error("one that says of no agent reads as clear")
	}
}

func TestClearedDoesNotGuess(t *testing.T) {
	dir := t.TempDir()
	if !cleared(t, dir) || !cleared(t, filepath.Join(dir, "none")) {
		t.Error("where no keeper ran is not clear")
	}
	for _, raw := range []string{"{", ""} {
		if err := os.WriteFile(runPath(dir), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if ok, err := Cleared(dir); ok || err == nil {
			t.Errorf("a damaged run.json reads %v, %v", ok, err)
		}
	}
	if err := os.WriteFile(runPath(dir), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cleared(t, dir) {
		t.Error("a run.json that names no boot reads as clear")
	}
}

// A run.json nobody may read: Stop says so at once and as what it is, so the caller
// can repair it, and does not wait as for a keeper that is slow to end.
func TestStopSaysWhatItMayNotRead(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	dir := tempDir(t)
	startMode(t, dir, "echo", Config{})
	if err := os.Chmod(runPath(dir), 0); err != nil {
		t.Fatal(err)
	}
	begun := time.Now()
	err := Stop(dir)
	if !errors.Is(err, ErrStillRunning) || !errors.Is(err, fs.ErrPermission) || time.Since(begun) > 3*time.Second {
		t.Errorf("Stop = %v after %s", err, time.Since(begun))
	}
	if err := os.Chmod(runPath(dir), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Stop(dir); err != nil {
		t.Errorf("after the repair: %v", err)
	}
}

// A keeper that stopped before it had an agent left nothing, and ending its directory
// does not lose that answer.
func TestReapEndKeepsAnAnswerThatWasGiven(t *testing.T) {
	dir := tempDir(t)
	boot, err := BootID()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeRun(dir, Run{Boot: boot, Run: "r", Tree: treeClear}); err != nil {
		t.Fatal(err)
	}
	if err := End(dir, filepath.Join(dir, "s"), ""); err != nil {
		t.Fatal(err)
	}
	if !cleared(t, dir) {
		t.Error("the directory no longer reads as clear")
	}
}

// A keeper that starts when its directory was judged and removed starts nothing and
// makes nothing, at whatever point of that it comes.
func TestReapStartsNothingInAFolderThatWent(t *testing.T) {
	needSockets(t)
	late := func(t *testing.T, dir, exe string, want error) {
		t.Helper()
		touched := filepath.Join(tempDir(t), "touched")
		opt := keeperOptions(t, dir, "touch", Config{}, "TOUCH="+touched)
		opt.Reap, opt.Exe = true, exe
		_, err := Start(opt)
		if err == nil {
			_ = Stop(dir)
		}
		if !errors.Is(err, want) {
			t.Errorf("Start = %v, want %v", err, want)
		}
		if exists(touched) {
			t.Error("the agent ran")
		}
	}
	gone := func(t *testing.T, dir string) {
		t.Helper()
		if exists(dir) {
			t.Error("there is a folder again")
		}
	}
	t.Run("it is held, then gone", func(t *testing.T) {
		dir := filepath.Join(tempDir(t), "keeper")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		held, err := Hold(dir, testSocket(t), "")
		if err != nil {
			t.Fatal(err)
		}
		defer held.Release()
		if !cleared(t, dir) {
			t.Error("a directory where nothing ran is not clear")
		}
		late(t, dir, "", ErrHeld)
		if err := held.Retire(); err != nil {
			t.Fatal(err)
		}
		late(t, dir, "", ErrStart)
		gone(t, dir)
		if !exists(dir + retiredSuffix) {
			t.Error("what was in it is not beside it")
		}
	})
	t.Run("it goes while the lock is taken", func(t *testing.T) {
		exe := filepath.Join(tempDir(t), "keeper"+losesFolder)
		if err := os.Symlink(testExe(t), exe); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(tempDir(t), "keeper")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		late(t, dir, exe, ErrStart)
		gone(t, dir)
	})
	t.Run("the keeper that settles a dead one", func(t *testing.T) {
		dir := filepath.Join(tempDir(t), "keeper")
		opt := keeperOptions(t, dir, "touch", Config{})
		opt.settles = true
		if _, err := Start(opt); !errors.Is(err, ErrStart) {
			t.Errorf("Start = %v", err)
		}
		gone(t, dir)
	})
}

// A keeper that came first is ended, with its agent, before the directory is held.
func TestHoldEndsAKeeperThatCameFirst(t *testing.T) {
	dir := tempDir(t)
	h, pids, _ := scattered(t, dir, "")
	held, err := Hold(dir, h.Socket, "")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if running(t, pids[0]) || running(t, pids[1]) || !cleared(t, dir) {
		t.Error("something of it still runs")
	}
	if free, err := lockFree(dir); err != nil || free {
		t.Errorf("the lock is free: %v, %v", free, err)
	}
	none, err := Hold(filepath.Join(dir, "none"), h.Socket, "")
	if err != nil || none.Retire() != nil || none.Release() != nil {
		t.Errorf("a directory that does not exist: %v", err)
	}
}
