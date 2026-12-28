package kit

import (
	"context"
	"errors"
	"net/url"
)

// The refusal codes a create can carry when a runtime needs a sign-in per
// session, mirrored from the service (`error.reason`).
const (
	ReasonNoFreeSeat     = "no-free-seat"
	ReasonSignInRequired = "sign-in-required"
)

type (
	// Accounts is `GET /v1/runtimes/{runtime}/accounts`. The route is answered
	// by the machine asked and never relayed.
	Accounts struct {
		Machine  MachineID `json:"machine"`
		Runtime  RuntimeID `json:"runtime"`
		Accounts []Account `json:"accounts"`
	}

	// Account is one account of a runtime. The counts are nil when the runtime
	// does not say them, which is not zero.
	Account struct {
		ID                  string      `json:"id"`
		Provider            string      `json:"provider"`
		State               string      `json:"state"`
		ResetsAt            string      `json:"resetsAt"`
		Reason              string      `json:"reason"`
		Default             bool        `json:"default"`
		Sessions            *int        `json:"sessions"`
		Seats               *int        `json:"seats"`
		SeatsFree           *int        `json:"seatsFree"`
		SeatsSignInRequired *int        `json:"seatsSignInRequired"`
		PlanLimits          *PlanLimits `json:"planLimits"`
	}

	// PlanLimits is how much of an account's plan is used.
	PlanLimits struct {
		Available bool         `json:"available"`
		Reason    string       `json:"reason"`
		Windows   []PlanWindow `json:"windows"`
	}

	// PlanWindow is one usage window of a plan.
	PlanWindow struct {
		Window      string  `json:"window"`
		UsedPercent float64 `json:"usedPercent"`
		ResetsAt    string  `json:"resetsAt"`
	}
)

// Default returns the account new sessions take.
func (a *Accounts) Default() (Account, bool) {
	if a == nil {
		return Account{}, false
	}
	for _, acc := range a.Accounts {
		if acc.Default {
			return acc, true
		}
	}
	return Account{}, false
}

// ReadAccounts reads a runtime's accounts from the machine client talks to.
func ReadAccounts(ctx context.Context, client *Client, runtime RuntimeID) (*Accounts, error) {
	resp, err := client.Get(ctx, "/v1/runtimes/"+url.PathEscape(string(runtime))+"/accounts")
	if err != nil {
		return nil, err
	}
	if serr := resp.Expect(200); serr != nil {
		return nil, serr
	}
	var out Accounts
	if err := resp.Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SeatRefusal turns a create refused for want of a seat into the skip a cell
// records, saying how many seats the case needs. It returns nil for every other
// error, which the caller keeps handling as before.
func SeatRefusal(err error, runtime RuntimeID, machine MachineID, caseID string) error {
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 409 {
		return nil
	}
	need := PeakSeats(caseID)
	if need < 1 {
		need = 1
	}
	switch ErrorReasonCode(se.Body) {
	case ReasonNoFreeSeat:
		return Skipf("needs %d free seat(s) of the %s runtime on %s at once and none is free: close a session or sign the account in once more for each (docs/install.md): %s",
			need, runtime, machine, ErrorReason(se.Body))
	case ReasonSignInRequired:
		return Skipf("needs %d signed-in seat(s) of the %s runtime on %s: sign the account in (docs/install.md): %s",
			need, runtime, machine, ErrorReason(se.Body))
	}
	return nil
}
