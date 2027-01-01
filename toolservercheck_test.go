package fleet

import (
	"encoding/json"
	"testing"
	"time"
)

func TestToolServerClosedSets(t *testing.T) {
	if got := len(ToolServerStates()); got != 3 {
		t.Fatalf("states = %d, want 3", got)
	}
	if got := len(ToolServerEvidences()); got != 2 {
		t.Fatalf("evidences = %d, want 2", got)
	}
	// Every reason in the answer table appears once.
	reasons := ToolServerReasons()
	seen := map[ToolServerReason]bool{}
	for _, r := range reasons {
		if r == "" {
			t.Fatal("empty reason in set")
		}
		if seen[r] {
			t.Fatalf("duplicate reason %q", r)
		}
		seen[r] = true
		if !ValidToolServerReason(r) {
			t.Fatalf("ValidToolServerReason(%q) = false", r)
		}
	}
	for want := range map[ToolServerReason]bool{
		ReasonToolServerNotConfigured: true, ReasonToolServerOutsideSelector: true,
		ReasonToolServerRuntimeTakesNone: true, ReasonToolServerRuntimeUnavailable: true,
		ReasonToolServerRuntimeCannotTell: true, ReasonToolServerCreateRefused: true,
		ReasonToolServerDependsOnMarker: true, ReasonToolServerMachineUnreachable: true,
		ReasonToolServerMachinePredatesCheck: true, ReasonToolServerMachineRefused: true,
		ReasonToolServerMachineAnswerUnusable: true, ReasonToolServerCannotConnect: true,
		ReasonToolServerServerUnavailable: true, ReasonToolServerProgramMissing: true,
		ReasonToolServerProgramNotExecutable: true, ReasonToolServerCredentialMissing: true,
		ReasonToolServerNetworkClosed: true, ReasonToolServerNotAvailable: true,
		ReasonToolServerCredentialDependsOnFolder: true, ReasonToolServerTimedOut: true,
		ReasonToolServerUnclearAnswer: true, ReasonToolServerCheckNotMade: true,
		ReasonToolServerOther: true,
	} {
		if !seen[want] {
			t.Errorf("reason %q missing from ToolServerReasons", want)
		}
	}
	if ValidToolServerReason("not-a-reason") || ValidToolServerReason("") {
		t.Fatal("unknown reason accepted")
	}
	if ValidToolServerState("true") || ValidToolServerState("") {
		t.Fatal("unknown state accepted")
	}
	if ValidToolServerEvidence("found") || ValidToolServerEvidence("") {
		t.Fatal("unknown evidence accepted")
	}
}

func TestValidToolServerAvailable(t *testing.T) {
	at := time.Now()
	cases := []struct {
		name string
		j    ToolServerJudgement
		ok   bool
	}{
		{"yes", ToolServerJudgement{State: ToolServerStateYes}, true},
		{"yes with reason", ToolServerJudgement{State: ToolServerStateYes, Reason: ReasonToolServerOther}, false},
		{"yes with evidence", ToolServerJudgement{State: ToolServerStateYes, Evidence: ToolServerEvidenceAnswered}, false},
		{"yes with time", ToolServerJudgement{State: ToolServerStateYes, CheckedAt: &at}, false},
		{"no", ToolServerJudgement{State: ToolServerStateNo, Reason: ReasonToolServerNotConfigured}, true},
		{"no outside", ToolServerJudgement{State: ToolServerStateNo, Reason: ReasonToolServerOutsideSelector}, true},
		{"no takes none", ToolServerJudgement{State: ToolServerStateNo, Reason: ReasonToolServerRuntimeTakesNone}, true},
		{"no other", ToolServerJudgement{State: ToolServerStateNo, Reason: ReasonToolServerOther}, true},
		{"no with reachable reason", ToolServerJudgement{State: ToolServerStateNo, Reason: ReasonToolServerCannotConnect}, false},
		{"no without reason", ToolServerJudgement{State: ToolServerStateNo}, false},
		{"not-known", ToolServerJudgement{State: ToolServerStateNotKnown, Reason: ReasonToolServerRuntimeUnavailable}, true},
		{"not-known machine", ToolServerJudgement{State: ToolServerStateNotKnown, Reason: ReasonToolServerMachineRefused}, true},
		{"not-known with reachable reason", ToolServerJudgement{State: ToolServerStateNotKnown, Reason: ReasonToolServerTimedOut}, false},
		{"not-known without reason", ToolServerJudgement{State: ToolServerStateNotKnown}, false},
		{"not-known evidence", ToolServerJudgement{State: ToolServerStateNotKnown, Reason: ReasonToolServerRuntimeCannotTell, Evidence: ToolServerEvidenceAnswered}, false},
		{"bad state", ToolServerJudgement{State: "maybe", Reason: ReasonToolServerOther}, false},
	}
	for _, tc := range cases {
		if got := ValidToolServerAvailable(tc.j); got != tc.ok {
			t.Errorf("%s: ValidToolServerAvailable = %v, want %v", tc.name, got, tc.ok)
		}
	}
}

func TestValidToolServerReachable(t *testing.T) {
	cases := []struct {
		name string
		j    ToolServerJudgement
		ok   bool
	}{
		{"yes answered", ToolServerJudgement{State: ToolServerStateYes, Evidence: ToolServerEvidenceAnswered}, true},
		{"yes program", ToolServerJudgement{State: ToolServerStateYes, Evidence: ToolServerEvidenceProgramFound}, true},
		{"yes no evidence", ToolServerJudgement{State: ToolServerStateYes}, false},
		{"yes with reason", ToolServerJudgement{State: ToolServerStateYes, Reason: ReasonToolServerOther, Evidence: ToolServerEvidenceAnswered}, false},
		{"no", ToolServerJudgement{State: ToolServerStateNo, Reason: ReasonToolServerCannotConnect}, true},
		{"no program missing", ToolServerJudgement{State: ToolServerStateNo, Reason: ReasonToolServerProgramMissing}, true},
		{"no network closed", ToolServerJudgement{State: ToolServerStateNo, Reason: ReasonToolServerNetworkClosed}, true},
		{"no other", ToolServerJudgement{State: ToolServerStateNo, Reason: ReasonToolServerOther}, true},
		{"no with available reason", ToolServerJudgement{State: ToolServerStateNo, Reason: ReasonToolServerNotConfigured}, false},
		{"no evidence", ToolServerJudgement{State: ToolServerStateNo, Reason: ReasonToolServerCannotConnect, Evidence: ToolServerEvidenceAnswered}, false},
		{"not-known", ToolServerJudgement{State: ToolServerStateNotKnown, Reason: ReasonToolServerTimedOut}, true},
		{"not-known not-available", ToolServerJudgement{State: ToolServerStateNotKnown, Reason: ReasonToolServerNotAvailable}, true},
		{"not-known available reason", ToolServerJudgement{State: ToolServerStateNotKnown, Reason: ReasonToolServerCreateRefused}, true},
		{"not-known machine reason", ToolServerJudgement{State: ToolServerStateNotKnown, Reason: ReasonToolServerMachineUnreachable}, true},
		{"not-known with no reason", ToolServerJudgement{State: ToolServerStateNotKnown}, false},
		{"not-known with no-reason code", ToolServerJudgement{State: ToolServerStateNotKnown, Reason: ReasonToolServerCannotConnect}, false},
		{"not-known evidence", ToolServerJudgement{State: ToolServerStateNotKnown, Reason: ReasonToolServerTimedOut, Evidence: ToolServerEvidenceAnswered}, false},
		{"bad state", ToolServerJudgement{State: "", Reason: ReasonToolServerOther}, false},
	}
	for _, tc := range cases {
		if got := ValidToolServerReachable(tc.j); got != tc.ok {
			t.Errorf("%s: ValidToolServerReachable = %v, want %v", tc.name, got, tc.ok)
		}
	}
}

func TestToolServerCheckJSONShape(t *testing.T) {
	at := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	c := ToolServerCheck{
		Machine: "m", Runtime: "opencode", CheckedAt: &at,
		Servers: []ToolServerRow{
			{Name: "docs", Available: ToolServerJudgement{State: ToolServerStateYes},
				Reachable: ToolServerJudgement{State: ToolServerStateYes, Evidence: ToolServerEvidenceAnswered, CheckedAt: &at}},
			{Name: "wiki", Available: ToolServerJudgement{State: ToolServerStateNo, Reason: ReasonToolServerNotConfigured},
				Reachable: ToolServerJudgement{State: ToolServerStateNotKnown, Reason: ReasonToolServerNotAvailable}},
		},
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	rows := back["servers"].([]any)
	first := rows[0].(map[string]any)
	avail := first["available"].(map[string]any)
	if _, ok := avail["reason"]; ok {
		t.Fatalf("available yes carries a reason: %s", raw)
	}
	if _, ok := avail["evidence"]; ok {
		t.Fatalf("available carries evidence: %s", raw)
	}
	if _, ok := avail["checkedAt"]; ok {
		t.Fatalf("available carries checkedAt: %s", raw)
	}
	reach := first["reachable"].(map[string]any)
	if reach["evidence"] != "answered" || reach["state"] != "yes" {
		t.Fatalf("reachable yes = %v", reach)
	}
	second := rows[1].(map[string]any)
	if second["reachable"].(map[string]any)["state"] != "not-known" {
		t.Fatalf("not known state: %s", raw)
	}
	// checkedAt absent when nil
	noOwner := ToolServerCheck{Machine: "m", Runtime: "codex", Servers: []ToolServerRow{}}
	raw, err = json.Marshal(noOwner)
	if err != nil {
		t.Fatal(err)
	}
	if back = nil; json.Unmarshal(raw, &back) != nil {
		t.Fatal("unmarshal")
	}
	if _, ok := back["checkedAt"]; ok {
		t.Fatalf("checkedAt present with nil owner: %s", raw)
	}
}
