package codex

import (
	"context"
	"errors"
	"slices"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Accounts implements driver.AccountManager. It reads the register and looks at the
// sign-in files from outside: it starts nothing and asks nobody. So a sign-in revoked
// elsewhere reads ok until something runs on it.
func (d *Driver) Accounts(context.Context) ([]fleet.RuntimeAccount, error) {
	doc := d.seats.view()
	def := doc.defaultAccount()
	out := make([]fleet.RuntimeAccount, 0, len(doc.Accounts))
	for _, a := range doc.Accounts {
		var seats, free, signInNeeded, held, unread int
		for _, s := range doc.Seats {
			if s.Account != a.ID {
				continue
			}
			seats++
			switch s.State {
			case seatFree:
				switch lookAtSignIn(d.seats.seatDir(s.ID)) {
				case signInThere:
					free++
				case signInGone:
					signInNeeded++
				default:
					unread++
				}
			case seatHeld:
				if s.Holder == d.reader { // borrowed to read the models, for a moment
					free++
				} else {
					held++
				}
			case seatSignInRequired:
				signInNeeded++
			}
		}
		none := "no session has reported this account's plan figures"
		if !slices.ContainsFunc(doc.Seats, func(s seatRecord) bool { return s.Account == a.ID && s.ProviderID != "" }) {
			none += ", and they are not asked for while Codex has not named the provider's id of the account"
		}
		row := fleet.RuntimeAccount{ID: a.ID, Provider: provider, Account: credentialAccount(a.Address, a.Plan),
			State: fleet.AccountOK, Default: a.ID == def, Sessions: &held,
			Seats: &seats, SeatsFree: &free, SeatsSignInRequired: &signInNeeded,
			PlanLimits: d.plans.figures(a.ID, none)}
		block := d.plans.block(a.ID)
		switch {
		case signInNeeded == seats:
			row.State, row.Reason = fleet.AccountSignInRequired, "none of this account's signed-in homes works; sign the account in again"
		case block != nil:
			// Seen at work, so it says more than a file that cannot be read.
			row.State, row.Reason, row.ResetsAt = fleet.AccountLimited, "the account is at a usage limit", block.ResetsAt
		case free == 0 && held == 0 && unread > 0:
			row.State, row.Reason = fleet.AccountUnknown, "the account's sign-in could not be read"
		}
		out = append(out, row)
	}
	return out, nil
}

// Credentials implements driver.CredentialReporter: a row for each account, whose sign-in
// Codex itself keeps, in the account's seats. It starts nothing and asks nobody.
func (d *Driver) Credentials() []fleet.RuntimeCredential {
	accounts, _ := d.Accounts(d.ctx) // it never fails
	out := make([]fleet.RuntimeCredential, 0, len(accounts))
	for _, a := range accounts {
		row := fleet.RuntimeCredential{Provider: a.Provider, Kind: fleet.CredentialSubscription, Source: fleet.SourceEngineStore,
			State: fleet.CredentialUsable, PlanLimits: a.PlanLimits, Account: a.Account}
		switch a.State { // a limit is no fault of the credential: planLimits and quotas say it
		case fleet.AccountSignInRequired:
			row.State, row.Reason = fleet.CredentialSignedOut, a.Reason
		case fleet.AccountUnknown:
			row.State, row.Reason = fleet.CredentialDegraded, a.Reason
		}
		out = append(out, row)
	}
	return out
}

// SetDefaultAccount implements driver.AccountManager. The id is the account's opaque
// digest already.
func (d *Driver) SetDefaultAccount(_ context.Context, id string) (string, error) {
	if err := d.seats.setDefault(id); err != nil {
		var fe *fleet.Error
		if errors.As(err, &fe) {
			fe.Machine = d.machine
		}
		return "", err
	}
	return id, nil
}

func credentialAccount(address, plan string) *fleet.RuntimeCredentialAccount {
	out := &fleet.RuntimeCredentialAccount{Email: address}
	if plan != "" {
		out.Plan = &plan
	}
	return out
}

var _ driver.AccountManager = (*Driver)(nil)
