package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/service"
)

// muster #524: a principal's humanRelayFor — load, doctor, reload, grant edit.

func TestHumanRelayForLoadsIntoThePrincipalAndRefusesAMalformedEntry(t *testing.T) {
	dir := t.TempDir()
	path := writeTestConfig(t, dir, []testPrincipal{
		{Name: "webui", Token: "a", Grants: []string{"send", "acting-person"}, HumanRelayFor: []string{"u-1@idp-a", "a@b@idp"}},
		{Name: "plain", Token: "b", Grants: []string{"read"}},
	}, nil)
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := cfg.principals()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ps[0].HumanRelayFor, ","); got != "u-1@idp-a,a@b@idp" || len(ps[1].HumanRelayFor) != 0 {
		t.Errorf("humanRelayFor = %v / %v", ps[0].HumanRelayFor, ps[1].HumanRelayFor)
	}

	for _, bad := range []string{"", "u-1", "@idp-a", "u-1@"} {
		path := writeTestConfig(t, t.TempDir(), []testPrincipal{
			{Name: "webui", Token: "a", Grants: []string{"send", "acting-person"}, HumanRelayFor: []string{bad}},
		}, nil)
		cfg, err := loadConfig(path)
		if err == nil {
			_, err = cfg.principals()
		}
		if err == nil || !strings.Contains(err.Error(), "humanRelayFor") || !strings.Contains(err.Error(), "webui") {
			t.Errorf("entry %q: err = %v, want a refusal naming the principal and the key", bad, err)
		}
	}
}

func TestCheckHumanRelayFor(t *testing.T) {
	list := []string{"u-1@idp-a"}
	for _, tc := range []struct {
		name   string
		ps     []service.Principal
		ok     bool
		status rowStatus
		said   string
	}{
		{"nobody names anyone: no row", []service.Principal{{Name: "a", Grants: []service.Grant{service.GrantSend}}}, false, "", ""},
		{"listed and able to match", []service.Principal{{Name: "webui", Grants: []service.Grant{service.GrantSend, service.GrantActingPerson}, HumanRelayFor: list}},
			true, statusPass, `"webui"`},
		{"listed on a principal that drops every claim", []service.Principal{{Name: "webui", Grants: []service.Grant{service.GrantSend}, HumanRelayFor: list}},
			true, statusWarn, "acting-person"},
		{"listed on one that already relays everyone", []service.Principal{{Name: "webui", Grants: []service.Grant{service.GrantActingPerson, service.GrantHumanRelay}, HumanRelayFor: list}},
			true, statusWarn, "narrows nothing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row, ok := checkHumanRelayFor(false, tc.ps)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v (%+v)", ok, tc.ok, row)
			}
			if ok && (row.Status != tc.status || !strings.Contains(row.Summary, tc.said) || row.ID != "principals.human-relay-for") {
				t.Errorf("row = %+v, want %s mentioning %q", row, tc.status, tc.said)
			}
		})
	}
	if _, ok := checkHumanRelayFor(true, []service.Principal{{Name: "x", HumanRelayFor: list}}); ok {
		t.Error("a config that did not load decides nothing")
	}
}

// With an inbox index set, a listed person is a relayed person: the
// "nobody relays a person" warning is not true, and the row says who does.
func TestDoctorHumanRelayCountsAListedPerson(t *testing.T) {
	_, bin, index := humanRelayFixture(t)
	ps := []testPrincipal{
		{Name: "sup", Token: "a", Grants: grants(supervisorList)},
		{Name: "webui", Token: "w", Grants: grants("send,acting-person"), HumanRelayFor: []string{"u-1@idp-a"}},
	}
	env := testDoctorEnv(map[string]string{
		"FLEET_MACHINE": "m1", "FLEET_TMUX_BIN": bin, "FLEET_INBOX_INDEX": index,
		"FLEET_CONFIG": writeTestConfig(t, t.TempDir(), ps, nil),
	})
	rows := runChecks(context.Background(), env)
	if row := rowByID(t, rows, "principals.human-relay"); row.Status != statusPass || !strings.Contains(row.Summary, "webui") {
		t.Errorf("principals.human-relay = %+v", row)
	}
	if row := rowByID(t, rows, "principals.human-relay-for"); row.Status != statusPass {
		t.Errorf("principals.human-relay-for = %+v", row)
	}

	// The same list on a principal with no acting-person does not count, and is warned about.
	ps[1].Grants = grants("send")
	env = testDoctorEnv(map[string]string{
		"FLEET_MACHINE": "m1", "FLEET_TMUX_BIN": bin, "FLEET_INBOX_INDEX": index,
		"FLEET_CONFIG": writeTestConfig(t, t.TempDir(), ps, nil),
	})
	rows = runChecks(context.Background(), env)
	if row := rowByID(t, rows, "principals.human-relay"); row.Status != statusWarn {
		t.Errorf("a list that can never match counted as a relayer: %+v", row)
	}
	if row := rowByID(t, rows, "principals.human-relay-for"); row.Status != statusWarn || !strings.Contains(row.Summary, "acting-person") {
		t.Errorf("principals.human-relay-for = %+v", row)
	}
}

func TestPrincipalDiff_AChangedHumanRelayForIsAChange(t *testing.T) {
	was := []service.Principal{{Name: "ui", Token: "t", HumanRelayFor: []string{"u-1@idp-a"}}, {Name: "same", Token: "s"}}
	now := []service.Principal{{Name: "ui", Token: "t", HumanRelayFor: []string{"u-1@idp-a", "u-2@idp-a"}}, {Name: "same", Token: "s"}}
	_, _, changed := principalDiff(was, now)
	if len(changed) != 1 || changed[0] != "ui" {
		t.Errorf("changed = %v, want only ui", changed)
	}
}

func TestRevokingActingPersonFromAListedPrincipalSaysTheListNowMatchesNothing(t *testing.T) {
	p := writeGrantsFixture(t, `{
  "principals": [
    {"name": "webui", "token": "t", "grants": ["send", "acting-person"], "humanRelayFor": ["u-1@idp-a"]}
  ]
}
`)
	out, err := edit(t, p, true, "webui", []string{"acting-person"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "humanRelayFor") || !strings.Contains(out, "labelled again") {
		t.Errorf("output does not say the list stopped matching:\n%s", out)
	}
	raw, _ := os.ReadFile(p)
	if !strings.Contains(string(raw), `"humanRelayFor"`) {
		t.Errorf("the rewrite dropped the list:\n%s", raw)
	}
	// Revoking something else says nothing about it.
	p = writeGrantsFixture(t, `{"principals":[{"name":"webui","token":"t","grants":["send","read","acting-person"],"humanRelayFor":["u-1@idp-a"]}]}`)
	if out, _ := edit(t, p, true, "webui", []string{"read"}, false); strings.Contains(out, "humanRelayFor") {
		t.Errorf("a note about a list nothing happened to:\n%s", out)
	}
	_ = filepath.Join
}
