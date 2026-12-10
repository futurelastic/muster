package tmux

import (
	"reflect"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #400: the Claude Code runtime has no catalogue to ask, so its models
// are declared — by the operator, else the aliases the CLI documents.
// muster #536: those aliases are every one the CLI's /model menu offers, each
// with the display name the CLI shows.

// wantAliases is the list and its labels in one place, so a release that adds
// an alias is one line here and one in models.go.
var wantAliases = []struct {
	id, label string
}{
	{"default", "Default"},
	{"best", "Best available"},
	{"fable", "Fable"},
	{"sonnet", "Sonnet"},
	{"opus", "Opus"},
	{"haiku", "Haiku"},
	{"sonnet[1m]", "Sonnet (1M context)"},
	{"opus[1m]", "Opus (1M context)"},
	{"opusplan", "Opus Plan"},
}

func TestModels_AliasesWhenNothingIsDeclared(t *testing.T) {
	d := New("m")
	got := d.Models()
	wantIDs := make([]string, len(wantAliases))
	wantLabels := make(map[string]string, len(wantAliases))
	for i, a := range wantAliases {
		wantIDs[i] = a.id
		wantLabels[a.id] = a.label
	}
	if got.Source != fleet.ModelsDeclared || !reflect.DeepEqual(got.IDs, wantIDs) {
		t.Errorf("Models() = %+v, want every documented alias, declared", got)
	}
	if !reflect.DeepEqual(got.Labels, wantLabels) {
		t.Errorf("Models().Labels = %v, want %v", got.Labels, wantLabels)
	}
	if got.ReadAt != nil || got.Default != nil {
		t.Errorf("Models() = %+v: nothing was read and the default is account-specific, so neither is reported", got)
	}
	// Every listed alias is one a running session can be switched to: the same
	// list feeds capabilities.switch, which types the id into the session.
	for _, a := range wantAliases {
		if !fleet.ValidSwitchValue(a.id) {
			t.Errorf("%q is listed but not a value a switch can type", a.id)
		}
	}
}

func TestModels_TheOperatorsListWins(t *testing.T) {
	d := New("m", WithModels([]string{"claude-opus-4-1", "sonnet"}))
	got := d.Models()
	if got.Source != fleet.ModelsDeclared || !reflect.DeepEqual(got.IDs, []string{"claude-opus-4-1", "sonnet"}) {
		t.Errorf("Models() = %+v, want the operator's list, declared", got)
	}
	if got.Labels != nil {
		t.Errorf("Models().Labels = %v: only the CLI knows what it calls an operator's ids", got.Labels)
	}
	// The caller's slice is not the driver's.
	got.IDs[0] = "tampered"
	if again := d.Models(); again.IDs[0] != "claude-opus-4-1" {
		t.Errorf("a caller reached the driver's list: %v", again.IDs)
	}
}

// A driver whose command was replaced runs some other agent program, and the
// aliases of this one say nothing about it.
func TestModels_NoneForAReplacedCommand(t *testing.T) {
	d := New("m", WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"true"} }))
	if got := d.Models(); got.Source != fleet.ModelsNone || len(got.IDs) != 0 {
		t.Errorf("Models() = %+v, want none", got)
	}
}
