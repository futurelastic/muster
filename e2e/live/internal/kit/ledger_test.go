package kit

import (
	"strings"
	"testing"
	"time"
)

func mustLedger(t *testing.T, body string) *Ledger {
	t.Helper()
	l, err := LoadLedger([]byte(body))
	if err != nil {
		t.Fatalf("LoadLedger(%s) failed: %v", body, err)
	}
	return l
}

func TestLedgerAcceptsAValidXFail(t *testing.T) {
	l := mustLedger(t, `[{"case":"L1/*/*/*/*","kind":"xfail","issue":613}]`)
	e := l.Match("L1/origin/claude-code/none/-")
	if e == nil || e.Issue != 613 {
		t.Fatalf("match = %+v, want issue 613", e)
	}
}

func TestLedgerRejectsMalformedRules(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"too few segments", `[{"case":"a/b/c","kind":"xfail","issue":1}]`},
		{"empty segment", `[{"case":"a//c/d/e","kind":"xfail","issue":1}]`},
		{"xfail without issue", `[{"case":"a/b/c/d/e","kind":"xfail"}]`},
		{"unknown kind", `[{"case":"a/b/c/d/e","kind":"flaky"}]`},
		{"quarantine without owner", `[{"case":"a/b/c/d/e","kind":"quarantine","since":"2026-01-01","until":"2026-02-01","reason":"r"}]`},
		{"quarantine without reason", `[{"case":"a/b/c/d/e","kind":"quarantine","owner":"o","since":"2026-01-01","until":"2026-02-01"}]`},
		{"quarantine bad date", `[{"case":"a/b/c/d/e","kind":"quarantine","owner":"o","since":"Jan 1","until":"2026-02-01","reason":"r"}]`},
		{"until before since", `[{"case":"a/b/c/d/e","kind":"quarantine","owner":"o","since":"2026-02-01","until":"2026-01-01","reason":"r"}]`},
		{"not json", `{`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := LoadLedger([]byte(c.body)); err == nil {
				t.Fatalf("LoadLedger(%s) accepted a bad rule", c.body)
			}
		})
	}
}

func TestLedgerMatchIsSegmentWise(t *testing.T) {
	l := mustLedger(t, `[
		{"case":"L2/*/*/*/*","kind":"xfail","issue":1},
		{"case":"L2/origin/claude-code/none/-","kind":"xfail","issue":2}
	]`)
	// First match in file order wins, even though the second is more exact.
	if e := l.Match("L2/origin/claude-code/none/-"); e == nil || e.Issue != 1 {
		t.Fatalf("first-match rule not honoured: %+v", e)
	}
	// A wildcard does not straddle a segment boundary.
	if e := l.Match("L2/origin"); e != nil {
		t.Fatalf("short key matched: %+v", e)
	}
	// A case the first pattern does not cover falls to the more exact rule.
	if e := l.Match("L9/origin/claude-code/none/-"); e != nil {
		t.Fatalf("unrelated case matched: %+v", e)
	}
}

func TestLedgerX6GridEntries(t *testing.T) {
	l, err := LoadLedgerFile("../../ledger.json")
	if err != nil {
		t.Fatalf("LoadLedgerFile: %v", err)
	}
	// The two X6 entries must excuse exactly the cells #636 is open for: the
	// open sender on either of the two runtimes it was measured on, and the unsandboxed sender on the
	// non-terminal runtime that cannot run the send command. The unsandboxed
	// terminal sender can run it, so its cell must stay uncovered: a failure
	// there is real, not an expected gap.
	cases := []struct {
		key    string
		wantXF bool
	}{
		{"X6-open/peer/opencode/cross/entry", true},
		{"X6-open/peer/claude-code-tmux/cross/entry", true},
		{"X6-none/peer/opencode/cross/entry", true},
		{"X6-none/peer/claude-code-tmux/cross/entry", false},
		// A runtime whose driver adds the messaging tool is not excused.
		{"X6-open/peer/codex/cross/entry", false},
	}
	for _, c := range cases {
		e := l.Match(c.key)
		if c.wantXF {
			if e == nil || e.Kind != LedgerXFail || e.Issue != 636 {
				t.Errorf("%s: match = %+v, want xfail #636", c.key, e)
			}
			continue
		}
		if e != nil {
			t.Errorf("%s: matched %+v, want no rule", c.key, e)
		}
	}
}

func TestLedgerClassify(t *testing.T) {
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	xfail := &LedgerEntry{Case: "a/b/c/d/e", Kind: LedgerXFail, Issue: 42}
	if v := Classify(false, xfail, now); v.Kind != KindXFail || v.Issue != 42 {
		t.Errorf("xfail + fail = %+v", v)
	}
	if v := Classify(true, xfail, now); v.Kind != KindXPass || v.Issue != 42 {
		t.Errorf("xfail + pass = %+v", v)
	}

	live := &LedgerEntry{Case: "a/b/c/d/e", Kind: LedgerQuarantine, Owner: "o", Since: "2026-01-01", Until: "2027-01-01", Reason: "r"}
	if v := Classify(false, live, now); v.Kind != KindQuarantined {
		t.Errorf("live quarantine + fail = %+v", v)
	}
	if v := Classify(true, live, now); v.Kind != KindPass {
		t.Errorf("live quarantine + pass = %+v", v)
	}

	last := &LedgerEntry{Case: "a/b/c/d/e", Kind: LedgerQuarantine, Owner: "o", Since: "2026-01-01", Until: "2026-12-22", Reason: "r"}
	if v := Classify(false, last, now); v.Kind != KindQuarantined {
		t.Errorf("quarantine on its inclusive last day should still hold: %+v", v)
	}
	expired := &LedgerEntry{Case: "a/b/c/d/e", Kind: LedgerQuarantine, Owner: "o", Since: "2026-01-01", Until: "2026-12-21", Reason: "r"}
	v := Classify(false, expired, now)
	if v.Kind != KindFail || !strings.Contains(v.Reason, "expired") {
		t.Errorf("expired quarantine + fail = %+v", v)
	}

	if v := Classify(true, nil, now); v.Kind != KindPass {
		t.Errorf("no rule + pass = %+v", v)
	}
	if v := Classify(false, nil, now); v.Kind != KindFail {
		t.Errorf("no rule + fail = %+v", v)
	}
}
