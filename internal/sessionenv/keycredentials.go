package sessionenv

import (
	"strings"

	fleet "github.com/futurelastic/muster"
)

// Which provider API keys this machine's entries give the sessions of a runtime
// (muster #497). Two drivers answer it: each starts an agent with these entries
// in its environment.

// OpencodeKeyProviders is one agent's own convention for which variable carries
// which provider's API key — the names it reads, whichever runtime drives it. It is deliberately SHORT: the
// runtime's provider catalogue moves weekly and many providers share a variable
// (one name serves four providers, another two) or need several; a name this
// table does not list is not reported, because naming a provider the runtime may
// not read it for is the guess this view replaces.
//
// Measured 2026-11-17 against the runtime's own catalogue (its `env` field per
// provider): each name below is listed by exactly one provider, and that is the
// one given. A name added here needs the same check.
var OpencodeKeyProviders = map[string]string{
	"OPENAI_API_KEY":               "openai",
	"ANTHROPIC_API_KEY":            "anthropic",
	"DEEPSEEK_API_KEY":             "deepseek",
	"OPENROUTER_API_KEY":           "openrouter",
	"GROQ_API_KEY":                 "groq",
	"MISTRAL_API_KEY":              "mistral",
	"XAI_API_KEY":                  "xai",
	"CEREBRAS_API_KEY":             "cerebras",
	"COHERE_API_KEY":               "cohere",
	"TOGETHER_API_KEY":             "togetherai",
	"FIREWORKS_API_KEY":            "fireworks-ai",
	"DEEPINFRA_API_KEY":            "deepinfra",
	"GOOGLE_GENERATIVE_AI_API_KEY": "google",
	"GEMINI_API_KEY":               "google",
	"GOOGLE_API_KEY":               "google",
}

// DeepseekKeyProviders is the DeepSeek Harness agent's own convention for which
// variable carries which provider's API key (muster #819). Measured against the
// measured release's `dsh-llm-deepseek-api-key`, whose provider id is
// `deepseek-official` and whose `apiKeyEnv` defaults to DEEPSEEK_API_KEY. Only the
// name that release lists is here.
var DeepseekKeyProviders = map[string]string{
	"DEEPSEEK_API_KEY": "deepseek-official",
}

// APIKeyPlanReason is why the row of an API key carries no plan figures.
const APIKeyPlanReason = "an API key is billed by use and has no subscription plan window"

// KeyRows says which entries give a runtime an API key and how.
type KeyRows struct {
	// Runtime is the one asked about.
	Runtime fleet.RuntimeId
	// Providers names the provider of each variable the agent reads a key from.
	Providers map[string]string
	// Name spells a variable as the platform compares it; nil leaves it as it is.
	Name func(string) string
	// Linked are the variables linked through the credentials routes.
	Linked map[string]bool
	// Permits is the machine's provider policy; nil permits every provider.
	Permits func(provider string) bool
}

// Credentials is one row per provider whose API key one of entries supplies to
// the runtime, in no order. An entry scoped to particular agents still counts:
// the view is of the runtime, and a session in that scope gets it.
//
// Where two entries serve one provider (the names an agent accepts for it), the
// row says the better of the two: a provider is usable when any of them is.
func (q KeyRows) Credentials(entries []Entry) []fleet.RuntimeCredential {
	byProvider := map[string]fleet.RuntimeCredential{}
	for _, e := range entries {
		name := e.Name
		if q.Name != nil {
			name = q.Name(name)
		}
		provider, known := q.Providers[name]
		if !known || e.FromFile == "" || !e.AppliesTo.ReachesRuntime(q.Runtime) || (q.Permits != nil && !q.Permits(provider)) {
			continue
		}
		row := fleet.RuntimeCredential{
			Provider:   provider,
			Kind:       fleet.CredentialAPIKey,
			Source:     fleet.SourceOperatorEnv,
			State:      fleet.CredentialUsable,
			PlanLimits: &fleet.PlanLimits{Reason: APIKeyPlanReason},
		}
		if q.Linked[e.Name] {
			row.Source = fleet.SourceLinked
		}
		if TemplatedFromFile(e.FromFile) {
			// A templated entry names one file per agent (muster #647), so
			// reading the raw fromFile would find no file at all and report a
			// key that is present for some agent as missing. The provider is
			// usable when ANY agent's file is: the row is of the runtime, and a
			// session in the entry's scope gets that agent's key.
			if why, usable := templatedKeyReason(e); !usable {
				row.State = fleet.CredentialDegraded
				row.Reason = why
			}
		} else if st, why := CheckFile(e.FromFile); st != FileUsable {
			row.State = fleet.CredentialDegraded
			row.Reason = KeyFileReason(e, st, why, q.Linked[e.Name])
		}
		if have, dup := byProvider[provider]; dup && have.State == fleet.CredentialUsable {
			continue
		}
		byProvider[provider] = row
	}
	out := make([]fleet.RuntimeCredential, 0, len(byProvider))
	for _, row := range byProvider {
		out = append(out, row)
	}
	return out
}

// KeyFileReason says, in a sentence with no path and none of the value, why a
// key file gives a session nothing. The variable's own name is safe and is what the
// operator needs to find the entry. A linked key is not the operator's to repair:
// it was put there through the credentials routes, so the sentence says to link it
// again.
func KeyFileReason(e Entry, st FileState, why string, linked bool) string {
	if linked {
		if st == FileAbsent {
			return "the key linked for " + e.Name + " is no longer stored; link it again"
		}
		return "the key linked for " + e.Name + " cannot be used: " + why + "; link it again"
	}
	var reason string
	if st == FileAbsent {
		reason = "the key file declared for " + e.Name + " does not exist"
	} else {
		reason = "the key file declared for " + e.Name + " cannot be used: " + why
	}
	if e.Required {
		return reason + "; a create is refused until an operator repairs it"
	}
	return reason + "; sessions start without it"
}

// templatedKeyReason is KeyFileReason for an entry whose fromFile carries the
// {agent} placeholder (muster #647): the provider is usable when any agent's
// file is, and when none is, the sentence names no path and none of the value.
// It is the entry's own variable name and, at most, the agent names the
// placeholder took.
func templatedKeyReason(e Entry) (reason string, usable bool) {
	suffix := ""
	if e.Required {
		suffix = "; a create is refused until an operator repairs it"
	}
	findings := AgentFiles(e.FromFile)
	if findings == nil {
		return "the key files templated for " + e.Name + " cannot be listed on this machine" + suffix, false
	}
	var unusable []string
	for _, f := range findings {
		if f.State == FileUsable {
			return "", true
		}
		if f.State == FileUnusable {
			unusable = append(unusable, f.Agent)
		}
	}
	if len(unusable) > 0 {
		return "every key file templated for " + e.Name + " is unusable (" +
			strings.Join(unusable, ", ") + ")" + suffix, false
	}
	return "no key file templated for " + e.Name + " is present on this machine yet" + suffix, false
}
