package codex

import (
	"context"
	"errors"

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
				held++
			case seatSignInRequired:
				signInNeeded++
			}
		}
		row := fleet.RuntimeAccount{ID: a.ID, Provider: provider, Account: credentialAccount(a.Address, a.Plan),
			State: fleet.AccountOK, Default: a.ID == def, Sessions: &held,
			Seats: &seats, SeatsFree: &free, SeatsSignInRequired: &signInNeeded,
			PlanLimits: &fleet.PlanLimits{Reason: "no session has reported this account's plan figures"}}
		switch {
		case signInNeeded == seats:
			row.State, row.Reason = fleet.AccountSignInRequired, "none of this account's signed-in homes works; sign the account in again"
		case free == 0 && held == 0 && unread > 0:
			row.State, row.Reason = fleet.AccountUnknown, "the account's sign-in could not be read"
		}
		out = append(out, row)
	}
	return out, nil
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
