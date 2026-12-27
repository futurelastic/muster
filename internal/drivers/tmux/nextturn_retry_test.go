package tmux

// muster #749: a session's hooks' directory belongs to the command the session
// was started with (muster #755), never to the name it has. A create that got no
// answer may still start its session, and that start carries the path: the
// directory outlives the retries, and the session found has it.

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/nextturn"
)

// hookDirOf is the directory the Stop hook of one start call points at, read the
// way the engine would read it: from the settings file that call names.
func hookDirOf(t *testing.T, args []string) string {
	t.Helper()
	got := settingsArgs(agentArgv(args))
	if len(got) != 1 {
		t.Fatalf("--settings given %d times: %v", len(got), got)
	}
	cmds := hookCommands(t, got[0], "Stop") // fails when the file is gone
	if len(cmds) == 0 {
		t.Fatalf("%s runs no Stop hook", got[0])
	}
	_, rest, _ := strings.Cut(cmds[len(cmds)-1], "--dir '")
	dir, _, ok := strings.Cut(rest, "'")
	if !ok {
		t.Fatalf("no --dir in %q", cmds[len(cmds)-1])
	}
	return dir
}

// instanceIn is what the run whose directory is dir is called.
func instanceIn(t *testing.T, dir string) string {
	t.Helper()
	run, err := nextTurnRun(dir)
	if err != nil {
		t.Fatalf("no run in %s: %v", dir, err)
	}
	return nextTurnInstance(filepath.Base(dir), run)
}

// takesAWaitingMessage runs the SessionStart hook of the session the start call
// args made, and asks whether the session can take a waiting message there.
func takesAWaitingMessage(t *testing.T, r *retryEnv, args []string, name string) {
	t.Helper()
	dir := hookDirOf(t, args)
	nextturn.Spool{Dir: dir}.Hook(nextturn.HookInput{Event: "SessionStart"}, time.Now())
	target, refusal, err := r.d.NextTurnCheck(context.Background(), fleet.SessionRef{ID: name})
	if err != nil || refusal != "" || target.Instance != instanceIn(t, dir) {
		t.Fatalf("check = %+v %q %v; the hooks write %s", target, refusal, err, dir)
	}
}

// sweepNow runs the directory sweep with every directory past its grace.
func sweepNow(t *testing.T, d *Driver, rows []paneRow) {
	t.Helper()
	old := d.now().Add(-time.Hour)
	for _, root := range d.dirRoots() {
		entries, err := os.ReadDir(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if err := os.Chtimes(filepath.Join(root, e.Name()), old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	d.sandboxMu.Lock()
	d.dirsSwept = time.Time{}
	d.sandboxMu.Unlock()
	d.sweepSessionDirs(context.Background(), rows)
}

func eachRelay(t *testing.T, f func(t *testing.T, r *retryEnv)) {
	for _, relay := range []bool{false, true} {
		t.Run("status line relay "+strconv.FormatBool(relay), func(t *testing.T) {
			f(t, newRetryEnv(t, WithNextTurnHook(testHookExe), WithStatusLineRelay("/opt/muster/muster", relay)))
		})
	}
}

// The first start lands late, before the second is asked or after it was never
// answered. Either way the session found runs hooks that are still there.
func TestNextTurn_AStartThatLandsLateKeepsItsDirectory(t *testing.T) {
	for _, landing := range []string{"before the retry", "before the second new-session"} {
		for _, name := range []string{"gamma", ""} {
			t.Run(landing+" name="+name, func(t *testing.T) {
				eachRelay(t, func(t *testing.T, r *retryEnv) {
					r.plans = []startPlan{startNever}
					_, err := r.create("k", plainSpec(r, name))
					unknownOutcome(t, err)
					first := r.startArgs(0)
					want := hookDirOf(t, first)
					sweepNow(t, r.d, nil) // nothing lists the session yet
					r.advance(pastQuiet)
					if landing == "before the retry" {
						r.addStarted(first)
					} else {
						r.before = func(n int, _ []string) {
							if n == 2 {
								r.addStarted(first)
							}
						}
					}
					got, err := r.create("k", plainSpec(r, name))
					if err != nil || !got.Replayed {
						t.Fatalf("retry = %+v, %v; want the first start adopted", got, err)
					}
					if dir := hookDirOf(t, first); dir != want {
						t.Fatalf("the first start's settings now point at %s, not %s", dir, want)
					}
					takesAWaitingMessage(t, r, first, got.ID)
				})
			})
		}
	}
}

// A second attempt that is refused, or unanswered too, leaves the first one's
// directory where it is: its start may still arrive.
func TestNextTurn_AFailedRetryLeavesTheEarlierAttemptsDirectory(t *testing.T) {
	for plan, label := range map[startPlan]string{startRefused: "refused", startNever: "unanswered"} {
		t.Run(label, func(t *testing.T) {
			eachRelay(t, func(t *testing.T, r *retryEnv) {
				r.plans = []startPlan{startNever, plan}
				_, err := r.create("k", plainSpec(r, "gamma"))
				unknownOutcome(t, err)
				first := r.startArgs(0)
				want := hookDirOf(t, first)
				r.advance(pastQuiet)
				if _, err := r.create("k", plainSpec(r, "gamma")); err == nil {
					t.Fatal("setup: the second attempt should fail")
				}
				sweepNow(t, r.d, nil)
				if dir := hookDirOf(t, first); dir != want {
					t.Fatalf("the settings now point at %s, not %s", dir, want)
				}
				r.addStarted(first)
				r.advance(pastQuiet)
				got, err := r.create("k", plainSpec(r, "gamma"))
				if err != nil || !got.Replayed {
					t.Fatalf("retry = %+v, %v; want the late start adopted", got, err)
				}
				takesAWaitingMessage(t, r, first, "gamma")
			})
		})
	}
}

// The second attempt's own session is the one that starts: it has the hooks in a
// directory of its own, and what the first one's start would run is untouched.
func TestNextTurn_ARetryThatStartsHasItsOwnDirectory(t *testing.T) {
	eachRelay(t, func(t *testing.T, r *retryEnv) {
		r.plans = []startPlan{startNever}
		_, err := r.create("k", plainSpec(r, "gamma"))
		unknownOutcome(t, err)
		first := hookDirOf(t, r.startArgs(0))
		r.advance(pastQuiet)
		if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
			t.Fatal(err)
		}
		if dir := hookDirOf(t, r.startArgs(1)); dir == first {
			t.Fatalf("the retry was given the first attempt's directory %s", dir)
		}
		takesAWaitingMessage(t, r, r.startArgs(1), "gamma")
		if got := hookDirOf(t, r.startArgs(0)); got != first {
			t.Fatalf("the first attempt's settings now point at %s, not %s", got, first)
		}
	})
}

// Another create that takes the name while one is unanswered neither removes nor
// is given that one's directory; its start still lands and takes a message.
func TestNextTurn_AnotherKeyUnderTheNameKeepsItsOwnDirectory(t *testing.T) {
	eachRelay(t, func(t *testing.T, r *retryEnv) {
		r.plans = []startPlan{startNever}
		_, err := r.create("a", plainSpec(r, "gamma"))
		unknownOutcome(t, err)
		first := r.startArgs(0)
		want := hookDirOf(t, first)
		if _, err := r.create("b", plainSpec(r, "gamma")); err != nil {
			t.Fatal(err)
		}
		if hookDirOf(t, r.startArgs(1)) == want {
			t.Fatal("two keys share a directory")
		}
		takesAWaitingMessage(t, r, r.startArgs(1), "gamma")
		sweepNow(t, r.d, nil)
		if got := hookDirOf(t, first); got != want {
			t.Fatalf("the unanswered attempt's settings point at %s, not %s", got, want)
		}
		r.remove("gamma")
		r.addStarted(first)
		r.advance(pastQuiet)
		got, err := r.create("a", plainSpec(r, "gamma"))
		if err != nil || !got.Replayed {
			t.Fatalf("retry = %+v, %v", got, err)
		}
		takesAWaitingMessage(t, r, first, "gamma")
	})
}

// A rename, through this service or behind its back, moves nothing: the session
// is still started with the same command, and a message kept for it is still
// its own. A service that restarted reads that command again.
func TestNextTurn_ARenamedSessionKeepsItsRunAndItsMessage(t *testing.T) {
	for _, how := range []string{"through the service", "behind its back", "behind its back, then a restart"} {
		t.Run(how, func(t *testing.T) {
			eachRelay(t, func(t *testing.T, r *retryEnv) {
				ctx := context.Background()
				if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
					t.Fatal(err)
				}
				takesAWaitingMessage(t, r, r.startArgs(0), "gamma")
				dir := hookDirOf(t, r.startArgs(0))
				instance := instanceIn(t, dir)
				msg := driver.NextTurnMessage{ID: "h1", Seq: 1, Text: "kept", Instance: instance}
				if err := r.d.StageNextTurn(ctx, fleet.SessionRef{ID: "gamma"}, msg); err != nil {
					t.Fatal(err)
				}
				if how == "through the service" {
					if _, err := r.d.List(ctx, testCaller, driver.ListFilter{}); err != nil { // a rename needs a sighting
						t.Fatal(err)
					}
					if _, err := r.d.Rename(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "gamma"}, "delta"); err != nil {
						t.Fatal(err)
					}
					r.fmu.Lock()
					r.cmds["delta"] = r.cmds["gamma"]
					r.fmu.Unlock()
				} else {
					r.rename("gamma", "delta")
				}
				if how == "behind its back, then a restart" {
					r.restart()
				}
				sweepNow(t, r.d, nil)
				ref := fleet.SessionRef{ID: "delta"}
				target, why, err := r.d.NextTurnCheck(ctx, ref)
				if err != nil || why != "" || target.Instance != instance {
					t.Fatalf("check = %+v %q %v", target, why, err)
				}
				if _, err := r.d.NextTurnPoll(ctx, ref, instance); err != nil {
					t.Fatalf("poll = %v", err)
				}
				if _, err := r.d.NextTurnPoll(ctx, fleet.SessionRef{ID: "gamma"}, instance); !errors.Is(err, fleet.ErrNoSuchSession) {
					t.Fatalf("poll of the old name = %v", err)
				}
				if got := (nextturn.Spool{Dir: dir}).Waiting(); got != 1 {
					t.Fatalf("waiting = %d", got)
				}
			})
		})
	}
}

// Another session takes a name a renamed one had, while the listing still runs,
// with and without something waiting for the renamed one: neither's directory is
// touched, and each answers for its own run.
func TestNextTurn_ANewSessionUnderARenamedOnesNameLeavesItAlone(t *testing.T) {
	for _, waiting := range []bool{false, true} {
		t.Run("a message waiting "+strconv.FormatBool(waiting), func(t *testing.T) {
			eachRelay(t, func(t *testing.T, r *retryEnv) {
				ctx := context.Background()
				if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
					t.Fatal(err)
				}
				takesAWaitingMessage(t, r, r.startArgs(0), "gamma")
				older := hookDirOf(t, r.startArgs(0))
				instance := instanceIn(t, older)
				if waiting {
					msg := driver.NextTurnMessage{ID: "h1", Seq: 1, Text: "for the older", Instance: instance}
					if err := r.d.StageNextTurn(ctx, fleet.SessionRef{ID: "gamma"}, msg); err != nil {
						t.Fatal(err)
					}
				}
				r.rename("gamma", "delta")
				if _, err := r.d.List(ctx, testCaller, driver.ListFilter{}); err != nil {
					t.Fatal(err)
				}
				if _, err := r.create("k2", plainSpec(r, "gamma")); err != nil {
					t.Fatal(err)
				}
				sweepNow(t, r.d, nil)
				younger := hookDirOf(t, r.startArgs(1))
				if younger == older {
					t.Fatal("the new session was given the renamed one's directory")
				}
				if got := hookDirOf(t, r.startArgs(0)); got != older || (nextturn.Spool{Dir: older}).Retired() {
					t.Fatalf("the renamed session's directory: %s, retired=%v", got, (nextturn.Spool{Dir: older}).Retired())
				}
				takesAWaitingMessage(t, r, r.startArgs(1), "gamma")
				takesAWaitingMessage(t, r, r.startArgs(0), "delta")
				if got := (nextturn.Spool{Dir: older}).Waiting(); got != map[bool]int{true: 1}[waiting] {
					t.Fatalf("waiting = %d", got)
				}
				if _, err := r.d.NextTurnPoll(ctx, fleet.SessionRef{ID: "gamma"}, instance); !errors.Is(err, fleet.ErrNoSuchSession) {
					t.Fatalf("the new session answers for the older run: %v", err)
				}
			})
		})
	}
}

// What a run that ended still holds is kept for two days from its end, however
// old its directory is.
func TestNextTurn_AnOldDirectoryIsKeptTwoDaysFromItsEnd(t *testing.T) {
	eachRelay(t, func(t *testing.T, r *retryEnv) {
		if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
			t.Fatal(err)
		}
		dir := hookDirOf(t, r.startArgs(0))
		instance := instanceIn(t, dir)
		spool := nextturn.Spool{Dir: dir}
		if err := spool.Stage(nextturn.Message{ID: "h1", Seq: 1, Text: "never read"}); err != nil {
			t.Fatal(err)
		}
		r.advance(10 * 24 * time.Hour)
		sweepNow(t, r.d, nil)
		if spool.Retired() {
			t.Fatal("a listed session's directory was marked over")
		}
		r.remove("gamma")
		sweepNow(t, r.d, nil) // the session is gone: the sweep is what finds out
		if _, err := os.Stat(dir); err != nil || !spool.Retired() {
			t.Fatalf("an old directory with a message in it: retired=%v, %v", spool.Retired(), err)
		}
		err := r.d.StageNextTurn(context.Background(), fleet.SessionRef{ID: "gamma"},
			driver.NextTurnMessage{ID: "h2", Seq: 2, Text: "too late", Instance: instance})
		if !errors.Is(err, fleet.ErrNoSuchSession) {
			t.Errorf("a run that is over was given a message: %v", err)
		}
		r.advance(47 * time.Hour)
		sweepNow(t, r.d, nil)
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("removed inside its two days: %v", err)
		}
		r.advance(2 * time.Hour)
		sweepNow(t, r.d, nil)
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("still there after its two days: %v", err)
		}
		if r.d.WithdrawNextTurn(fleet.SessionRef{ID: "gamma"}, instance, "h1") {
			t.Error("taken back from a directory that is gone")
		}
	})
}

// A close removes the hooks' directory with the session's others, and keeps it
// while it holds what the service has yet to read.
func TestNextTurn_ACloseKeepsOnlyADirectoryWithSomethingLeft(t *testing.T) {
	for _, waiting := range []bool{false, true} {
		t.Run("a message waiting "+strconv.FormatBool(waiting), func(t *testing.T) {
			eachRelay(t, func(t *testing.T, r *retryEnv) {
				if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
					t.Fatal(err)
				}
				dir := hookDirOf(t, r.startArgs(0))
				instance := instanceIn(t, dir)
				if waiting {
					if err := (nextturn.Spool{Dir: dir}).Stage(nextturn.Message{ID: "h1", Seq: 1, Text: "x"}); err != nil {
						t.Fatal(err)
					}
				}
				dirs, err := r.d.closingDirs(context.Background(), listedRow(t, r.d, "gamma"))
				if err != nil {
					t.Fatal(err)
				}
				r.remove("gamma")
				r.d.removeSessionDirs(dirs)
				r.d.releaseDirs(dirs)
				_, err = os.Stat(dir)
				if !waiting && !os.IsNotExist(err) {
					t.Fatalf("an empty directory outlived its session: %v", err)
				}
				if waiting && (err != nil || !(nextturn.Spool{Dir: dir}).Retired() ||
					!r.d.WithdrawNextTurn(fleet.SessionRef{ID: "gamma"}, instance, "h1")) {
					t.Fatalf("what it held cannot be taken back: %v", err)
				}
			})
		})
	}
}

// An id comes back once the directories under it are gone. What was kept for the
// run before is not the next one's.
func TestNextTurn_ARunThatGetsAnEarlierOnesIDIsAnotherRun(t *testing.T) {
	eachRelay(t, func(t *testing.T, r *retryEnv) {
		ctx := context.Background()
		if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
			t.Fatal(err)
		}
		dir := hookDirOf(t, r.startArgs(0))
		earlier := instanceIn(t, dir)
		r.remove("gamma")
		sweepNow(t, r.d, nil)
		if _, err := r.create("k2", plainSpec(r, "gamma")); err != nil {
			t.Fatal(err)
		}
		second := r.startArgs(1)
		if hookDirOf(t, second) != dir {
			t.Fatalf("setup: the second run should take the free id, got %s", hookDirOf(t, second))
		}
		takesAWaitingMessage(t, r, second, "gamma")
		ref := fleet.SessionRef{ID: "gamma"}
		if _, err := r.d.NextTurnPoll(ctx, ref, earlier); !errors.Is(err, fleet.ErrNoSuchSession) {
			t.Errorf("the first run is still polled as there: %v", err)
		}
		err := r.d.StageNextTurn(ctx, ref, driver.NextTurnMessage{ID: "h1", Seq: 1, Text: "for the first", Instance: earlier})
		if !errors.Is(err, fleet.ErrNoSuchSession) {
			t.Errorf("staged for the first run: %v", err)
		}
	})
}

// A directory named in a start command only as part of a longer argument is not
// that session's: it is kept, and the session takes no message from it.
func TestNextTurn_ADirectoryMerelyMentionedIsNotTheSessionsOwn(t *testing.T) {
	r := newRetryEnv(t, WithNextTurnHook(testHookExe), WithStatusLineRelay("/opt/muster/muster", false))
	if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
		t.Fatal(err)
	}
	takesAWaitingMessage(t, r, r.startArgs(0), "gamma")
	dir := hookDirOf(t, r.startArgs(0))
	r.f.addSession(fakeSession{name: "elsewhere", paneID: "%77", cwd: r.cwd, pid: 901, created: r.now.Unix(), title: "2_1_220"}, idleFixtureFor("gamma"))
	r.fmu.Lock()
	r.cmds["elsewhere"] = "agent " + filepath.Join(dir, "settings.json.bak") + " " + filepath.Join(dir, "box")
	r.fmu.Unlock()
	_, why, err := r.d.NextTurnCheck(context.Background(), fleet.SessionRef{ID: "elsewhere"})
	if err != nil || !strings.Contains(why, "without the hook") {
		t.Fatalf("check = %q %v", why, err)
	}
	r.remove("gamma")
	sweepNow(t, r.d, nil)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a directory a command names was removed: %v", err)
	}
}

// Start commands that cannot be read say nothing about a session: not that it
// has no hooks, and not that the run a message was kept for has ended.
func TestNextTurn_UnreadStartCommandsAreUnknownNotAbsent(t *testing.T) {
	r := newRetryEnv(t, WithNextTurnHook(testHookExe))
	if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
		t.Fatal(err)
	}
	instance := instanceIn(t, hookDirOf(t, r.startArgs(0)))
	r.restart() // nothing remembered
	r.lookErr = errors.New("no server")
	ref := fleet.SessionRef{ID: "gamma"}
	if _, why, err := r.d.NextTurnCheck(context.Background(), ref); err == nil || errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("check = %q %v", why, err)
	}
	if _, err := r.d.NextTurnPoll(context.Background(), ref, instance); err == nil || errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("poll = %v", err)
	}
}

// A start that did arrive is waited for no longer, though its key is still
// pending: once that session is gone its directory goes with the next sweep.
func TestNextTurn_AStartThatArrivedIsNotAwaited(t *testing.T) {
	eachRelay(t, func(t *testing.T, r *retryEnv) {
		r.plans = []startPlan{startNever}
		_, err := r.create("k", plainSpec(r, "gamma"))
		unknownOutcome(t, err)
		first := r.startArgs(0)
		dir := hookDirOf(t, first)
		sweepNow(t, r.d, nil)
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("an awaited start's directory: %v", err)
		}
		r.addStarted(first)
		nextturn.Spool{Dir: dir}.Hook(nextturn.HookInput{Event: "SessionStart"}, time.Now())
		r.remove("gamma")
		sweepNow(t, r.d, nil)
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("still awaited after it arrived: %v", err)
		}
	})
}

// A start the multiplexer refused never arrives: its directory goes with it,
// without waiting for a sweep.
func TestNextTurn_ARefusedCreateDropsItsDirectory(t *testing.T) {
	eachRelay(t, func(t *testing.T, r *retryEnv) {
		r.plans = []startPlan{startRefused}
		if _, err := r.create("k", plainSpec(r, "gamma")); err == nil {
			t.Fatal("setup: the start should be refused")
		}
		entries, err := os.ReadDir(r.d.nextTurnRoot())
		if err != nil || len(entries) != 0 {
			t.Fatalf("left behind: %v, %v", entries, err)
		}
	})
}

// A hooks' root that cannot be listed says nothing about which sessions have
// one: a session is not taken to be without, or gone.
func TestNextTurn_ARootThatCannotBeListedIsNotNoHooks(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("file modes do not stop this user from listing")
	}
	r := newRetryEnv(t, WithNextTurnHook(testHookExe), WithStatusLineRelay("/opt/muster/muster", false))
	if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
		t.Fatal(err)
	}
	takesAWaitingMessage(t, r, r.startArgs(0), "gamma")
	instance := instanceIn(t, hookDirOf(t, r.startArgs(0)))
	root := r.d.nextTurnRoot()
	defer func() { _ = os.Chmod(root, 0o700) }()
	ctx, ref := context.Background(), fleet.SessionRef{ID: "gamma"}
	for _, mode := range []os.FileMode{0o300, 0o000} {
		r.restart() // nothing remembered
		if err := os.Chmod(root, mode); err != nil {
			t.Fatal(err)
		}
		_, perr := r.d.NextTurnPoll(ctx, ref, instance)
		target, why, cerr := r.d.NextTurnCheck(ctx, ref)
		// With search permission the directory can still be read; without it
		// nothing can be said.
		if mode == 0o300 && (perr != nil || cerr != nil || why != "" || target.Instance != instance) {
			t.Errorf("%v: poll %v; check %+v %q %v", mode, perr, target, why, cerr)
		}
		if mode == 0 && (perr == nil || cerr == nil || errors.Is(perr, fleet.ErrNoSuchSession) || errors.Is(cerr, fleet.ErrNoSuchSession)) {
			t.Errorf("%v: poll %v; check %q %v", mode, perr, why, cerr)
		}
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

// The unanswered start arrives, is given a message and ends, and the same key
// then starts another session. That one is not given the message.
func TestNextTurn_ASecondRunUnderTheKeyIsNotGivenTheFirstRunsMessage(t *testing.T) {
	eachRelay(t, func(t *testing.T, r *retryEnv) {
		ctx := context.Background()
		r.plans = []startPlan{startNever}
		_, err := r.create("k", plainSpec(r, "gamma"))
		unknownOutcome(t, err)
		first := r.startArgs(0)
		r.addStarted(first)
		spool := nextturn.Spool{Dir: hookDirOf(t, first)}
		spool.Hook(nextturn.HookInput{Event: "SessionStart"}, time.Now())
		ref := fleet.SessionRef{ID: "gamma"}
		target, why, err := r.d.NextTurnCheck(ctx, ref)
		if why != "" || err != nil {
			t.Fatal(why, err)
		}
		msg := driver.NextTurnMessage{ID: "h1", Seq: 1, Text: "for the first run", Instance: target.Instance}
		if err := r.d.StageNextTurn(ctx, ref, msg); err != nil {
			t.Fatal(err)
		}
		r.remove("gamma")
		r.advance(pastQuiet)
		if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
			t.Fatal(err)
		}
		second := r.startArgs(1)
		if hookDirOf(t, second) == spool.Dir {
			t.Fatal("the second run was given the first one's directory")
		}
		takesAWaitingMessage(t, r, second, "gamma")
		if _, err := r.d.NextTurnPoll(ctx, ref, target.Instance); !errors.Is(err, fleet.ErrNoSuchSession) {
			t.Errorf("the first run is still polled as there: %v", err)
		}
	})
}

// A message that waits on a session of the service's own is still taken and
// followed while the default server cannot be listed (muster #857). A session
// that is not on the service's own server stays unknown, not gone.
func TestNextTurn_WorksWhileTheDefaultListingFails(t *testing.T) {
	r := newRetryEnv(t, WithNextTurnHook(testHookExe), WithServer("muster-x"))
	legacy := &fakeMux{
		sessions: []fakeSession{{name: "legacy", paneID: "%1", cwd: "/work/legacy", pid: 300, created: 1785600002, title: "2_1_220"}},
		captures: map[string]string{"%1": idleFixtureFor("legacy")},
	}
	var broken atomic.Bool
	var refusal atomic.Bool
	r.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
		if len(args) > 2 && args[0] == "-L" {
			if out, err, handled := r.mux(ctx, args[2:]); handled {
				return out, err, true
			}
			out, err := r.f.exec(ctx, "tmux", args[2:]...)
			return out, err, true
		}
		if (broken.Load() || refusal.Load()) && (args[0] == "list-panes" || args[0] == "list-sessions") {
			if refusal.Load() {
				return nil, errors.New("no server running on /tmp/tmux-501/default"), true
			}
			return nil, errors.New("server exited unexpectedly"), true
		}
		out, err := legacy.exec(ctx, "tmux", args...)
		return out, err, true
	})
	if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
		t.Fatal(err)
	}
	dir := hookDirOf(t, r.startArgs(0))
	broken.Store(true)

	takesAWaitingMessage(t, r, r.startArgs(0), "gamma")
	ctx := context.Background()
	ref := fleet.SessionRef{ID: "gamma"}
	msg := driver.NextTurnMessage{ID: "m1", Seq: 1, Text: "hello", Instance: instanceIn(t, dir),
		ExpiresAt: fleet.Timestamp(time.Now().Add(time.Hour))}
	if err := r.d.StageNextTurn(ctx, ref, msg); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if _, err := r.d.NextTurnPoll(ctx, ref, msg.Instance); err != nil {
		t.Errorf("poll of the service's own session: %v", err)
	}

	gone := fleet.SessionRef{ID: "legacy"}
	if _, _, err := r.d.NextTurnCheck(ctx, gone); !isDefaultUnread(err) || errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("check of a session that may be on the unread server: %v", err)
	}
	if _, err := r.d.NextTurnPoll(ctx, gone, msg.Instance); !isDefaultUnread(err) {
		t.Errorf("poll of a session that may be on the unread server: %v", err)
	}

	// Now the listing refuses the way a default server that has gone away does:
	// `no server running on <path>`. On macOS that refusal is believed gone
	// only when the kernel's socket table no longer shows the path; here the
	// path is still there, so the refusal is unproven and the session stays
	// unknown, not gone (muster #868).
	refusal.Store(true)
	r.d.goos = "darwin"
	r.d.socketControl = func() (net.Listener, string, func(), error) {
		return nopListener{"/c0ntrol-868"}, "/c0ntrol-868", nil, nil
	}
	r.d.socketTableRun = func(context.Context, string) ([]byte, error) {
		return []byte("/c0ntrol-868\n/tmp/tmux-501/default\n"), nil
	}
	if _, _, err := r.d.NextTurnCheck(ctx, gone); !isDefaultUnread(err) || errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("check of a session whose server refused: %v", err)
	}
	if _, err := r.d.NextTurnPoll(ctx, gone, msg.Instance); !isDefaultUnread(err) {
		t.Errorf("poll of a session whose server refused: %v", err)
	}
}
