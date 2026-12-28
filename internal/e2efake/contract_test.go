package e2efake

// The contract: one list of cases, run through the service against every
// registered runtime.

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
)

type contractCase struct {
	name     string
	scenario Scenario
	// act drives the session. What it returns is judged with the reading, after
	// every read was made; anything else that goes wrong ends the case in it.
	act func(h *harness) func(fleet.RecordPage, fleet.TurnsPage) error
	// closes ends the session after the reads, so there is no read after a
	// restart.
	closes func(h *harness) error
}

// wantEntries is the predicate over a record: who wrote each entry, a tool call
// marked, and how many turns there are. A system entry is the runtime's own
// notice (a refused turn), not a part of the exchange; the goldens pin it.
func wantEntries(turnCount int, want ...string) func(fleet.RecordPage, fleet.TurnsPage) error {
	return func(rec fleet.RecordPage, trn fleet.TurnsPage) error {
		got := []string{}
		for _, m := range rec.Messages {
			if m.Kind == fleet.RecordKindSystem {
				continue
			}
			who := string(m.Role)
			if m.Tool != nil {
				who += "/tool"
			}
			got = append(got, who)
		}
		if !slices.Equal(got, want) {
			return fmt.Errorf("record entries are %v, want %v", got, want)
		}
		if len(trn.Turns) != turnCount {
			return fmt.Errorf("turns holds %d assistant turns, want %d", len(trn.Turns), turnCount)
		}
		return nil
	}
}

// oneTurn sends one prompt and expects the one exchange.
func oneTurn(h *harness) func(fleet.RecordPage, fleet.TurnsPage) error {
	h.ask("hello there")
	return wantEntries(1, "user", "assistant")
}

// mirrored sends one prompt and expects the entries the engine recorded, in its
// order (muster #811): nothing is added for a message it never wrote, and one it
// wrote late stays late.
func mirrored(want ...string) func(*harness) func(fleet.RecordPage, fleet.TurnsPage) error {
	return func(h *harness) func(fleet.RecordPage, fleet.TurnsPage) error {
		h.ask("hello there")
		return wantEntries(1, want...)
	}
}

func both(a, b func(fleet.RecordPage, fleet.TurnsPage) error) func(fleet.RecordPage, fleet.TurnsPage) error {
	return func(r fleet.RecordPage, t fleet.TurnsPage) error { return errors.Join(a(r, t), b(r, t)) }
}

var contractCases = []contractCase{
	{name: "echo_once",
		scenario: turns(turn(echo(), says("reply one"), idle())),
		act:      oneTurn},
	{name: "echo_none",
		scenario: turns(turn(says("reply one"), idle())),
		act:      mirrored("assistant")},
	{name: "echo_late",
		scenario: turns(turn(says("reply one"), echo(), idle())),
		act:      mirrored("assistant", "user")},
	{name: "echo_twice",
		scenario: turns(turn(echo(), echo(), says("reply one"), idle())),
		act:      oneTurn},
	{name: "send_idle",
		scenario: turns(turn(echo(), says("reply one"), idle())),
		act: func(h *harness) func(fleet.RecordPage, fleet.TurnsPage) error {
			h.await(fleet.StatusIdle)
			h.ask("hello there")
			said := func(rec fleet.RecordPage, _ fleet.TurnsPage) error {
				if len(rec.Messages) == 0 || rec.Messages[0].Text != "hello there" {
					return errors.New("the record does not open with the words that were sent")
				}
				return nil
			}
			return both(wantEntries(1, "user", "assistant"), said)
		}},
	{name: "second_send",
		scenario: turns(turn(echo(), says("reply one"), idle()), turn(echo(), says("reply two"), idle())),
		act: func(h *harness) func(fleet.RecordPage, fleet.TurnsPage) error {
			h.ask("first of all")
			h.ask("and then")
			return wantEntries(2, "user", "assistant", "user", "assistant")
		}},
	{name: "send_after_error",
		scenario: turns(turn(echo(), fails("the provider refused the turn")), turn(echo(), says("reply two"), idle())),
		act: func(h *harness) func(fleet.RecordPage, fleet.TurnsPage) error {
			st := h.ask("first of all")
			if st.LastTurn == nil || st.LastTurn.Outcome != "failed" {
				h.t.Errorf("after a turn that ended in an error, lastTurn is %+v", st.LastTurn)
			}
			h.ask("and then")
			return wantEntries(1, "user", "user", "assistant")
		}},
	{name: "tool_call",
		scenario: turns(turn(echo(), calls("bash", `{"command":"make build"}`), result("built"), says("done"), idle())),
		act: func(h *harness) func(fleet.RecordPage, fleet.TurnsPage) error {
			h.ask("build it")
			completed := func(rec fleet.RecordPage, _ fleet.TurnsPage) error {
				for _, m := range rec.Messages {
					if m.Tool != nil && m.Tool.Status == fleet.RecordToolCompleted && m.Tool.Result == "built" {
						return nil
					}
				}
				return errors.New("the record holds no completed call with its result")
			}
			return both(wantEntries(1, "user", "assistant/tool", "assistant"), completed)
		}},
	{name: "question_respond",
		scenario: turns(turn(echo(), asksQuestion("which one?", "the first", "the second"), says("thank you"), idle())),
		act: func(h *harness) func(fleet.RecordPage, fleet.TurnsPage) error {
			h.sendQueued("choose")
			p := h.await(fleet.StatusWaitingInput).Prompt
			if p == nil || p.Kind != "" || p.Nonce == "" || len(p.Options) < 2 ||
				p.Options[0] != "the first" || p.Options[1] != "the second" {
				h.t.Fatalf("waiting on input with the prompt %+v", p)
			}
			var r fleet.DeliveryReceipt
			h.into(h.request("POST", h.sessionPath("/respond"), map[string]any{"choice": 1, "nonce": p.Nonce}),
				"respond", &r)
			if r.Outcome != fleet.OutcomeSubmitted {
				h.t.Fatalf("respond: outcome %q: %s", r.Outcome, r.Reason)
			}
			h.await(fleet.StatusIdle)
			if got := h.be.Answers(h.t); !slices.Equal(got, []int{1}) {
				h.t.Errorf("the engine was answered %v, want option 1", got)
			}
			return func(fleet.RecordPage, fleet.TurnsPage) error { return nil }
		}},
	{name: "permission_respond",
		scenario: turns(turn(echo(), asksPermission("bash"), says("done"), idle())),
		act: func(h *harness) func(fleet.RecordPage, fleet.TurnsPage) error {
			h.sendQueued("build it")
			st := h.await(fleet.StatusWaitingInput)
			p := st.Prompt
			if p == nil || len(p.Options) != 3 || p.Nonce == "" {
				h.t.Fatalf("waiting on input with the prompt %+v", p)
			}
			var r fleet.DeliveryReceipt
			h.into(h.request("POST", h.sessionPath("/respond"), map[string]any{"choice": 1, "nonce": p.Nonce}),
				"respond", &r)
			if r.Outcome != fleet.OutcomeSubmitted {
				h.t.Fatalf("respond: outcome %q: %s", r.Outcome, r.Reason)
			}
			h.await(fleet.StatusIdle)
			if got := h.be.Answers(h.t); !slices.Equal(got, []int{1}) {
				h.t.Errorf("the engine was answered %v, want option 1", got)
			}
			return wantEntries(1, "user", "assistant")
		}},
	{name: "interrupt",
		scenario: turns(turn(echo(), says("working on it"), barrier("never")), turn(echo(), says("reply two"), idle())),
		act: func(h *harness) func(fleet.RecordPage, fleet.TurnsPage) error {
			h.sendQueued("start")
			h.await(fleet.StatusWorking)
			if res := h.request("POST", h.sessionPath("/interrupt"), nil); res.status != http.StatusAccepted {
				h.t.Fatalf("interrupt: %s", res)
			}
			h.await(fleet.StatusIdle)
			h.ask("again")
			// The cut message ended in an error, which the record leaves out.
			return wantEntries(1, "user", "user", "assistant")
		}},
	{name: "close",
		scenario: turns(turn(echo(), says("reply one"), idle())),
		act:      oneTurn,
		closes: func(h *harness) error {
			if res := h.request("DELETE", h.sessionPath(""), nil); res.status/100 != 2 {
				h.t.Fatalf("close: %s", res)
			}
			if res := h.request("GET", h.sessionPath(""), nil); res.status != http.StatusNotFound {
				return fmt.Errorf("a closed session is read with %d, want 404", res.status)
			}
			return nil
		}},
}

func caseNames() []string {
	var out []string
	for _, c := range contractCases {
		out = append(out, c.name)
	}
	return out
}

func runCase(t *testing.T, rt Runtime, c contractCase) {
	h := newHarness(t, rt, c.scenario)
	h.create()
	predicate := c.act(h)

	first := h.read()
	again := h.read()
	var closed error
	var later rawReading
	if c.closes != nil {
		closed = c.closes(h)
	} else {
		h.restart()
		later = h.read()
	}

	doc, err := normalise(first, h.be.Root())
	if err != nil {
		t.Fatal(err)
	}
	same := func(what string, r rawReading) {
		if r.record == nil {
			return
		}
		got, err := normalise(r, h.be.Root())
		if err != nil {
			t.Error(err)
			return
		}
		if string(got) != string(doc) {
			t.Errorf("%s differs:\n%s\nfirst read:\n%s", what, got, doc)
		}
	}
	same("the second read", again)
	same("the read after a restart", later)

	var rec fleet.RecordPage
	var trn fleet.TurnsPage
	h.into(answer{http.StatusOK, first.record}, "record", &rec)
	h.into(answer{http.StatusOK, first.turns}, "turns", &trn)
	judge(t, rt.Name(), c.name, errors.Join(predicate(rec, trn), closed))
	compareGolden(t, rt.Name(), c.name, doc)
}

// ran counts the cases of the list each runtime ran in this pass; a runtime that
// skipped itself is marked so. TestContractListComplete reads it.
var (
	ranMu       sync.Mutex
	ran         = map[string]int{}
	skipped     = map[string]bool{}
	contractRan bool
)

// parallelRuntime is a runtime whose cases share nothing and may run beside each
// other, so many at a time.
type parallelRuntime interface{ Parallel() int }

func TestRuntimeContract(t *testing.T) {
	clear(ran)
	clear(skipped)
	contractRan = true
	if len(runtimes) == 0 {
		skip(t, "no runtime is registered on this platform")
	}
	for _, rt := range runtimes {
		t.Run(rt.Name(), func(t *testing.T) {
			var slots chan struct{}
			if p, ok := rt.(parallelRuntime); ok {
				slots = make(chan struct{}, p.Parallel())
			}
			// A cleanup runs after the parallel cases are done too.
			t.Cleanup(func() {
				fmt.Printf("contract: %s ran %d of %d cases\n", rt.Name(), ran[rt.Name()], len(contractCases))
			})
			for _, c := range contractCases {
				t.Run(c.name, func(t *testing.T) {
					if slots != nil {
						t.Parallel()
						slots <- struct{}{}
						defer func() { <-slots }()
					}
					defer func() {
						ranMu.Lock()
						defer ranMu.Unlock()
						if t.Skipped() {
							skipped[rt.Name()] = true
						} else {
							ran[rt.Name()]++
						}
					}()
					runCase(t, rt, c)
				})
			}
		})
	}
}

func TestContractListComplete(t *testing.T) {
	want := []string{"echo_once", "echo_none", "echo_late", "echo_twice", "send_idle", "second_send",
		"send_after_error", "tool_call", "question_respond", "permission_respond", "interrupt", "close"}
	got := caseNames()
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("the list holds %v, want %v", got, want)
	}
	// The count is judged only where the whole contract ran in this process: a
	// -run that names one case is not a short list.
	if f := flag.Lookup("test.run"); !contractRan || (f != nil && strings.Contains(f.Value.String(), "/")) {
		return
	}
	for _, rt := range runtimes {
		if !skipped[rt.Name()] && ran[rt.Name()] != len(want) {
			t.Errorf("%s ran %d of %d cases", rt.Name(), ran[rt.Name()], len(want))
		}
	}
}
