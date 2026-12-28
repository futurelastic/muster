package tmux

import (
	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The models a create on this runtime may name (muster #400).
//
// The CLI this driver runs has no catalogue endpoint a service can ask, so the
// list is never "read from the runtime". It is either what the operator
// declared for this machine (WithModels) or the aliases the CLI documents, and
// either way the source is "declared": a value outside the list may still work,
// and a client keeps accepting one.

// claudeModelMaker is who makes the models the CLI runs.
const claudeModelMaker = "anthropic"

// claudeModelAliases are the model aliases the CLI documents for its model
// flag, in the documentation's order, each with the display name a client shows
// (muster #536, #995). They are names the CLI resolves itself, so they stay
// valid as the models behind them change: a release that adds an alias is one
// line here.
var claudeModelAliases = []struct {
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

// WithModels sets the model ids this machine's operator declares for a create
// on this runtime. Empty keeps the documented aliases. The composition root
// validates the ids (cmd/muster) before they get here.
func WithModels(ids []string) Option {
	return func(d *Driver) { d.declaredModels = append([]string(nil), ids...) }
}

// Models implements driver.ModelsReporter: the operator's declared list, else
// the CLI's documented aliases, else "none" for a driver whose command was
// replaced — it then runs some other agent program, and the aliases of this
// one say nothing about it, nor does who made its models.
//
// Every model of this CLI is one maker's (muster #997). An alias carries its
// display name, an operator's list naming one included; an operator's other ids
// carry none, because only the CLI knows what it calls them.
// The default is always null: the CLI's own default depends on the account it
// is signed in with.
func (d *Driver) Models() fleet.RuntimeModels {
	ids := append([]string(nil), d.declaredModels...)
	if len(ids) == 0 {
		if !d.buildsClaudeArgv {
			return fleet.NoModels()
		}
		for _, alias := range claudeModelAliases {
			ids = append(ids, alias.id)
		}
	}
	got := fleet.RuntimeModels{Source: fleet.ModelsDeclared, IDs: ids}
	if d.buildsClaudeArgv {
		got.Labels, got.Makers = map[string]string{}, map[string]string{}
		for _, alias := range claudeModelAliases {
			got.Labels[alias.id] = alias.label
		}
		for _, id := range ids {
			got.Makers[id] = claudeModelMaker
		}
	}
	return got.Normalized()
}

var _ driver.ModelsReporter = (*Driver)(nil)
