package opencode

import (
	"sort"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/grant"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// Which provider credentials this machine can give a session, as a client reads
// them (muster #497).
//
// A client that wants to know "can this runtime use provider X here" used to have
// two bad ways to find out: run the runtime's own `auth list` from its own PATH
// (a different program, a different home, a different account from the one the
// service starts), or copy the names of this service's sessionEnv entries. The
// service is the party that starts the runtime and holds the key files, the
// sign-in and the provider policy, so it answers.
//
// What is reported, and what is not:
//
//   - A NAME and a STATE, never a value, a key file's path or a token. A reason is
//     a sentence for a person and holds none of those either.
//   - Answered from what the driver already holds, with no request to the runtime
//     or a provider. The one read made is of each declared key file, to say
//     whether a session created now would find a usable value there; it is read
//     fresh, as a create reads it, so a rotation shows at once.
//   - The provider policy applies exactly as it does to the sign-in (grant.go): a
//     credential for a provider the policy does not permit is absent. A
//     credential makes a provider usable; it does not allow it.
//   - Own rows only, like `grants`. A peer's credentials are that peer's to say.
//
// Three sources exist on the wire and this driver reports two:
//
//   - operator-env: a sessionEnv entry that supplies a provider's API key.
//   - grant: the subscription sign-in this service stores and renews.
//   - engine-store (the runtime's own credential store) is NOT reported, because
//     sessions do not read it. Every session runs with an XDG_DATA_HOME of its
//     own (env.go), so the store the service user signed in to is not under any
//     session; listing it would promise a credential no session has. Shared mode
//     (one runtime this driver does not own) cannot say either, and reports none.

// keyEnvProviders and keyFileReason are shared with the other runtime that
// drives this agent (internal/sessionenv).
var keyEnvProviders = sessionenv.OpencodeKeyProviders

var keyFileReason = sessionenv.KeyFileReason

// Credentials implements driver.CredentialReporter: the provider credentials a
// session of this driver can be given, in provider order, the API keys before the
// sign-in within a provider.
func (d *Driver) Credentials() []fleet.RuntimeCredential {
	// Shared mode has no per-session environment and no per-session auth file: a
	// server this driver did not start holds whatever it holds, and the service
	// cannot read it without asking the runtime.
	if d.shared != nil {
		return nil
	}
	out := d.envCredentials()
	if g, ok := d.grantRow(); ok {
		out = append(out, fleet.RuntimeCredential{
			Provider:   g.Provider,
			Kind:       fleet.CredentialSubscription,
			Source:     fleet.SourceGrant,
			State:      credentialStateOfGrant(g.State),
			Reason:     g.Reason,
			PlanLimits: d.subscriptionPlanLimits(g),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].Kind == fleet.CredentialAPIKey && out[j].Kind != fleet.CredentialAPIKey
	})
	return out
}

var _ driver.CredentialReporter = (*Driver)(nil)

// Reasons a credential row carries no plan figures (muster #532). Each is a
// sentence for a person and names no token, path or provider body.
const (
	planReasonNotRead  = "this service does not read the plan's usage on this machine"
	planReasonPolicy   = "the provider policy does not permit openai, so the plan's usage is not read"
	planReasonSignedIn = "the sign-in is not usable, so the plan's usage cannot be read"
)

// subscriptionPlanLimits is the plan figures of the sign-in's row: the last reading
// the service made on its own interval, never a request made for this call. A
// sign-in that is not usable, or a machine that reads none, says so and why.
func (d *Driver) subscriptionPlanLimits(g fleet.RuntimeGrant) *fleet.PlanLimits {
	if !d.providers.permits(grant.ProviderOpenAI) {
		return &fleet.PlanLimits{Reason: planReasonPolicy}
	}
	if d.planUsage == nil {
		return &fleet.PlanLimits{Reason: planReasonNotRead}
	}
	if g.State != fleet.GrantOK && g.State != fleet.GrantDegraded {
		return &fleet.PlanLimits{Reason: planReasonSignedIn}
	}
	u := d.planUsage.Usage()
	if !u.Available || len(u.Windows) == 0 {
		reason := u.Reason
		if reason == "" {
			reason = planReasonNotRead
		}
		return &fleet.PlanLimits{Reason: reason}
	}
	out := &fleet.PlanLimits{Available: true}
	for _, w := range u.Windows {
		out.Windows = append(out.Windows, fleet.PlanWindow{
			Window:      w.Window,
			UsedPercent: w.UsedPercent,
			ResetsAt:    w.ResetsAt.UTC(),
		})
	}
	at := u.FetchedAt.UTC().Truncate(time.Second)
	out.FetchedAt = &at
	return out
}

// credentialStateOfGrant is the grant's state in the credential's vocabulary.
// A state it does not know is not usable, which is how the wire reads one too.
func credentialStateOfGrant(s fleet.GrantState) fleet.CredentialState {
	switch s {
	case fleet.GrantOK:
		return fleet.CredentialUsable
	case fleet.GrantDegraded:
		return fleet.CredentialDegraded
	case fleet.GrantRevoked:
		return fleet.CredentialRevoked
	}
	return fleet.CredentialSignedOut
}

// envCredentials is one row per provider whose API key a sessionEnv entry
// supplies to this runtime (sessionenv.KeyRows).
func (d *Driver) envCredentials() []fleet.RuntimeCredential {
	entries, linked := d.effectiveSessionEnv()
	return sessionenv.KeyRows{Runtime: d.runtime, Providers: keyEnvProviders, Name: envKey, Linked: linked,
		Permits: d.providers.permits}.Credentials(entries)
}
