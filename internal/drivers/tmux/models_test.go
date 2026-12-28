package tmux

import (
	"reflect"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #400: the Claude Code runtime has no catalogue to ask, so its models
// are declared — by the operator, else the aliases the CLI documents.
// muster #536, #995: every documented alias is listed, each with a display name.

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
	wantMakers := make(map[string]string, len(wantAliases))
	for i, a := range wantAliases {
		wantIDs[i] = a.id
		wantLabels[a.id] = a.label
		wantMakers[a.id] = "anthropic" // muster #997
	}
	if got.Source != fleet.ModelsDeclared || !reflect.DeepEqual(got.IDs, wantIDs) {
		t.Errorf("Models() = %+v, want every documented alias, declared", got)
	}
	if !reflect.DeepEqual(got.Labels, wantLabels) {
		t.Errorf("Models().Labels = %v, want %v", got.Labels, wantLabels)
	}
	if !reflect.DeepEqual(got.Makers, wantMakers) {
		t.Errorf("Models().Makers = %v, want %v", got.Makers, wantMakers)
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
	// muster #997: a known alias keeps its name, another id has none, and every
	// one of them is this CLI's maker's.
	if !reflect.DeepEqual(got.Labels, map[string]string{"sonnet": "Sonnet"}) {
		t.Errorf("Models().Labels = %v: only the CLI knows what it calls an operator's own ids", got.Labels)
	}
	if !reflect.DeepEqual(got.Makers, map[string]string{"claude-opus-4-1": "anthropic", "sonnet": "anthropic"}) {
		t.Errorf("Models().Makers = %v", got.Makers)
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
	// An operator's list on it is still listed, with nothing said of the models.
	d = New("m", WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"true"} }),
		WithModels([]string{"sonnet"}))
	if got := d.Models(); got.Source != fleet.ModelsDeclared || got.Labels != nil || got.Makers != nil {
		t.Errorf("Models() = %+v, want the list alone", got)
	}
}
