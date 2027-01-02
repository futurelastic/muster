package opencode

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"
)

// muster #816: every goroutine this driver starts is listed here, with the test
// that drives its recover, or the reason it needs none. A new start fails this
// test until it says which (recover.go). The key is the file and the function
// that starts it.
//
// Not starts of this driver's own, and so not listed: the goroutine os/exec runs
// to copy a runtime's log into logCapture, which splits lines and matches two
// patterns, and the goroutines net/http serves requests on, which it recovers.
var goroutineStarts = map[string][]goroutineStart{
	"adopt.go:newAdoptedProcess": {{reason: "asks only whether a pid is alive"}},

	"bus.go:join":        {{test: "TestRecover_AFollowerThatPanickedGetsAGapAndTheOthersGoOn"}},
	"bus.go:leave":       {{reason: "a timer that closes an unused connection; reads nothing"}},
	"bus.go:startLocked": {{test: "TestRecover_ABusLoopThatPanickedConnectsAgain, and per event TestRecover_ABusEventThatPanickedIsAGapOnTheSameConnection"}},
	"bus.go:loop":        {{test: "TestRecover_ABusLoopThatPanickedConnectsAgain"}},
	"bus.go:lose":        {{reason: "a timer that closes an unused connection; reads nothing"}},

	"catalogrefresh.go:startCatalogRefresh": {{test: "TestRecover_AStartUpCatalogReadThatPanickedKeepsTheStoredList"}},

	"compat_wire2.go:openWire2Events":      {{reason: "part of `muster compat`, a command of its own; the service never runs it"}},
	"compat_wire2_stub.go:startCompatStub": {{reason: "part of `muster compat`; an http.Server, which recovers its handlers"}},

	"engineflight.go:coalescedGet": {{test: "TestRecord_ASharedReadThatPanickedIsAnErrorNotTheEnd"}},

	"memguard.go:watchOOM": {{reason: "reads the process's exit and the kernel's counters; a kill for memory asks the engine nothing"}},
	"memguard.go:startMemorySweep": {{test: "TestRecover_AMemoryPassThatPanickedOnOneSessionChecksTheOthers, " +
		"TestRecover_AStopForMemoryWhoseReadPanickedStillStops, TestRecover_ABudgetPassWhoseIdleReadPanickedStillGivesMemoryBack"}},

	"messagingtool.go:askMessagingInBackground": {{test: "TestRecover_AMessagingQuestionThatPanickedIsUnconfirmed, TestRecover_ALateMessagingReportThatPanicked"}},

	"move.go:startMove": {{test: "TestRecover_AMoveThatPanicked"}},

	// Recovered since muster #808.
	"nextturn.go:followNextTurn": {{test: "TestRecover_ANextTurnFollowerThatPanickedLeavesTheMessageWaiting"}},

	"opencode.go:Shutdown":    {{reason: "stops or detaches a process; asks the engine nothing"}},
	"opencode.go:trackServer": {{reason: "waits for a process to exit and reports what the driver already holds"}},

	"ops.go:List": {{test: "TestRecover_AListingThatPanickedLosesOnlyWhatItWasReading"}},

	"orphans.go:startDirSweep": {{reason: "walks directories and the process table; asks no engine"}},

	"park.go:startIdleSweep": {{test: "TestRecover_AnIdlePassThatPanickedOnOneSessionChecksTheOthers"}},

	"process.go:spawnServerWire": {{reason: "waits for a process to exit"}},

	"recordevent.go:recordGrew": {{test: "TestSubscribe_RecordReadPanicCostsOneEvent"}},

	"resume.go:resume": {{test: "TestRecover_AStartThatPanickedAtAServiceStartListsTheSessionUnknown, TestRecover_AnAdoptionThatPanickedStartsANewRuntime"}},

	"sandboxmeasure.go:refreshSandboxAsync": {{test: "TestRecover_ASandboxMeasurementThatPanickedIsTakenAgain"}},

	"scratch.go:scratchOf": {{reason: "sums file sizes"}},

	"sendledger.go:submit": {{test: "TestRecover_ASendThatPanicked"}},

	"statuscache.go:startReadLocked": {{test: "TestRecover_ASharedStatusReadThatPanickedIsAnErrorForItsWaiters"}},

	"stops.go:followRefusals": {
		{reason: "a timer that ends an unused follow; reads nothing"},
		{reason: "only waits for the follow to end; its events are handled on the bus tap, which recovers"},
	},

	"subscribe.go:Subscribe":     {{reason: "waits for a connection the feed's loop opens; reads nothing of the engine's"}},
	"subscribe.go:attachOrRetry": {{test: "TestRecover_ALateAttachThatPanickedEndsTheStreamAsAGap"}},
	"subscribe.go:openBus":       {{reason: "a timer that cancels a connection attempt; reads nothing"}},

	"toolservercheck.go:remoteCheck": {{test: "TestRecover_ARemoteToolCheckThatPanickedAnswersItsWaitersNotKnown"}},

	"trail.go:turnOverTrail": {{reason: "reads the process table"}},

	"wedge.go:startReplace": {{test: "TestRecover_AReplacementThatPanickedIsNotLeftRestarting"}},
}

type goroutineStart struct{ test, reason string }

func TestEveryGoroutineIsRecoveredOrSaysWhyNot(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	found := map[string]int{}
	tests := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if strings.HasSuffix(name, "_test.go") {
				tests[fn.Name.Name] = true
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.GoStmt:
					found[name+":"+fn.Name.Name]++
				case *ast.CallExpr:
					// The calls that run a function on a goroutine of its own.
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
						if pkg, ok := sel.X.(*ast.Ident); ok {
							switch pkg.Name + "." + sel.Sel.Name {
							case "time.AfterFunc", "context.AfterFunc", "lowprio.Go":
								found[name+":"+fn.Name.Name]++
							}
						}
					}
				}
				return true
			})
		}
	}

	var keys []string
	for k := range found {
		keys = append(keys, k)
	}
	for k := range goroutineStarts {
		if found[k] == 0 {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		if got, want := found[k], len(goroutineStarts[k]); got != want {
			t.Errorf("%s starts %d goroutine(s) and %d are listed: list each with the test that drives its recover, or the reason it has none", k, got, want)
		}
		for _, s := range goroutineStarts[k] {
			if (s.test == "") == (s.reason == "") {
				t.Errorf("%s: an entry says either a test or a reason", k)
			}
			for _, word := range strings.Fields(s.test) {
				if name := strings.TrimRight(word, ","); strings.HasPrefix(name, "Test") && !tests[name] {
					t.Errorf("%s names %s, which is not a test here", k, name)
				}
			}
		}
	}
}
