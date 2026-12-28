package codex

import (
	"context"
	"slices"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/logtext"
)

// The models (ADR 901 § 3). Codex takes a model it does not have without a word, so a
// create's is checked against the list of the session's own server. The newest list is
// kept beside the register, for a client that asks before any session runs.

// modelsName is the state document (models.json).
const modelsName = "models"

// maker is who makes the models this runtime lists (muster #997).
const maker = "openai"

type model struct {
	ID      string
	Name    string // the server's display name (muster #997), "" where it gave none
	Hidden  bool
	Default bool
	Efforts []string
}

// readModels asks the server for its models, hidden ones included: those it takes too.
func (c *conn) readModels(ctx context.Context) ([]model, error) {
	var out []model
	params := map[string]any{"includeHidden": true}
	for {
		var page struct {
			Data []struct {
				Model   string `json:"model"`
				Name    string `json:"displayName"`
				Hidden  bool   `json:"hidden"`
				Default bool   `json:"isDefault"`
				Efforts []struct {
					Effort string `json:"reasoningEffort"`
				} `json:"supportedReasoningEfforts"`
			} `json:"data"`
			Next *string `json:"nextCursor"`
		}
		if err := c.call(ctx, "model/list", params, &page); err != nil {
			return nil, err
		}
		for _, m := range page.Data {
			got := model{ID: m.Model, Name: m.Name, Hidden: m.Hidden, Default: m.Default, Efforts: []string{}}
			for _, e := range m.Efforts {
				got.Efforts = append(got.Efforts, e.Effort)
			}
			out = append(out, got)
		}
		if page.Next == nil || *page.Next == "" {
			return out, nil
		}
		params["cursor"] = *page.Next
	}
}

// checkModel reads the list, keeps it, and refuses a model or an effort the server does
// not have. A list that cannot be read refuses only a create that named one.
func (d *Driver) checkModel(ctx context.Context, l *link, name, effort string) error {
	outer := ctx
	ctx, cancel := context.WithTimeout(ctx, d.limits.models)
	defer cancel()
	all, err := l.readModels(ctx)
	if err == nil && len(all) > 0 {
		d.keepModels(all)
	}
	switch {
	case outer.Err() != nil:
		return outer.Err()
	case l.over():
		return errServerGone
	case name == "" && effort == "":
		return nil
	case err != nil || len(all) == 0:
		return &gateError{kind: fleet.ErrorUnreachable, again: true,
			text: "Codex could not say which models it has, so the model or effort this create names could not be checked"}
	}
	i := slices.IndexFunc(all, func(m model) bool { return m.ID == name || (name == "" && m.Default) })
	switch {
	case i < 0 && name != "":
		return &gateError{kind: fleet.ErrorInvalid, text: "the codex runtime has no model " + quoted(name) + "; it has " + shownModels(all)}
	case i < 0:
		return &gateError{kind: fleet.ErrorInvalid, text: "Codex names no default model, so an effort needs a model beside it"}
	case effort != "" && !slices.Contains(all[i].Efforts, effort):
		return &gateError{kind: fleet.ErrorInvalid,
			text: "the model " + quoted(all[i].ID) + " does not take the effort " + quoted(effort) + "; it takes " + strings.Join(all[i].Efforts, ", ")}
	}
	return nil
}

func quoted(s string) string { return `"` + clip(s, 80) + `"` }

func shownModels(all []model) string {
	var names []string
	for _, m := range all {
		if !m.Hidden {
			names = append(names, m.ID)
		}
	}
	return strings.Join(names, ", ")
}

func (d *Driver) keepModels(all []model) {
	at := d.now().UTC()
	got := fleet.RuntimeModels{Source: fleet.ModelsFromRuntime, ReadAt: &at, IDs: []string{}, Efforts: map[string][]string{},
		Labels: map[string]string{}, Makers: map[string]string{}}
	for _, m := range all {
		if m.Hidden {
			continue
		}
		got.IDs = append(got.IDs, m.ID)
		got.Efforts[m.ID] = m.Efforts
		got.Makers[m.ID] = maker
		if m.Name != "" {
			got.Labels[m.ID] = m.Name
		}
		if m.Default {
			got.Default = &m.ID
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.models = got
	if err := d.seats.store.Save(modelsName, got); err != nil {
		d.logf("codex: the list of models could not be kept: %s", logtext.Text(bareCause(err), logMax))
	}
}

// loadModels is the list an earlier run of the service kept.
func (d *Driver) loadModels() {
	var got fleet.RuntimeModels
	if found, err := d.seats.store.Load(modelsName, &got); err == nil && found && got.Source == fleet.ModelsFromRuntime {
		got.Stored = true
		d.models = got
	}
}

// Models implements driver.ModelsReporter, from what a session's server last said.
func (d *Driver) Models() fleet.RuntimeModels {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.models.Source == "" {
		return fleet.NoModels()
	}
	return d.models
}

// pins say what became of the model and effort a create named: the server's own word for
// the thread's settings, once it has given one.
func pins(rec record, v *view) *fleet.PinOutcome {
	b := rec.Start
	if b == nil || (b.Model == "" && b.Effort == "") {
		return nil
	}
	pin := func(asked, used string) *fleet.PinResult {
		switch {
		case asked == "":
			return nil
		case b.SwitchedAt != "" && b.SwitchedAt == v.newest():
			return fleet.PinUnresolved(asked, "it was switched and goes with the session's next turn")
		case v.Model == "":
			return fleet.PinUnresolved(asked, "it was checked against the server's list and goes with every turn; the server has not named the thread's settings yet")
		}
		return fleet.PinResolved(asked, used, asked == used, fleet.PinObserved, "the server named it as the thread's setting")
	}
	return &fleet.PinOutcome{Model: pin(b.Model, v.Model), Effort: pin(b.Effort, v.Effort)}
}
