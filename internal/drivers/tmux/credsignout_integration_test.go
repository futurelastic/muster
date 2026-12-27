//go:build !windows

package tmux

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #628 against a real multiplexer, with testdata/fakeclaude-signin.sh as
// the CLI. The names match CredentialLoginLive so CI runs them with the
// sign-in's own.
//
// Run with FLEET_TMUX_INTEGRATION=1 and a multiplexer on PATH.

func signOut(t *testing.T, d *Driver, account string, confirmed bool) (fleet.CredentialRemoval, error) {
	t.Helper()
	out, _, err := d.RevokeLogin(context.Background(), signInProvider,
		driver.RevokeRequest{Account: account, Confirmed: confirmed})
	return out, err
}

func TestCredentialLoginLiveSignOutIsProvedByASession(t *testing.T) {
	g := newSignInRig(t)
	d := g.driver
	start, err := d.StartLogin(signInProvider)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := d.SubmitLoginCode(signInProvider, start.ID, []byte("ABCD-1234#WXYZ-5678")); err != nil {
		t.Fatalf("submit code: %v", err)
	}
	pollLogin(t, d, start.ID, fleet.LoginApproved, 90*time.Second)

	// Without the confirmation the call is refused and the sign-in stays.
	var fe *fleet.Error
	if _, err := signOut(t, d, "", false); !errors.As(err, &fe) || fe.Reason != fleet.ReasonConfirmRevokeRequired {
		t.Fatalf("unconfirmed sign-out = %v", err)
	}
	if !g.exists(g.marker("signed-in")) || g.exists(filepath.Join(g.root, "tripwire")) {
		t.Fatal("an unconfirmed sign-out ran")
	}

	// The proof run happens again, and this time it is refused.
	if err := os.Remove(g.marker("proof-ran")); err != nil {
		t.Fatal(err)
	}
	out, err := signOut(t, d, "", true)
	if err != nil {
		t.Fatalf("sign-out: %v", err)
	}
	if !out.Removed || out.State != fleet.LoginSignedOut || out.Revocation != fleet.RevocationConfirmed ||
		out.LoginKind != fleet.LoginKindInteractive || out.AccountID != primaryAccountID ||
		out.Account == nil || out.Account.Email != "person@example.invalid" {
		t.Fatalf("answer = %+v", out)
	}
	if !g.exists(g.marker("proof-ran")) {
		t.Fatal("signed out was answered without a proof session")
	}
	if g.exists(g.marker("signed-in")) {
		t.Fatal("the sign-in is still stored")
	}
	// A second instance, with nothing cached, reads the same.
	pollCurrent(t, g.newDriver(), fleet.LoginSignedOut, 60*time.Second)
	// And this one no longer answers its cached approval.
	pollCurrent(t, d, fleet.LoginSignedOut, 60*time.Second)

	// Again, with nothing left to revoke.
	again, err := signOut(t, d, "", true)
	if err != nil || again.Removed || again.State != fleet.LoginSignedOut {
		t.Fatalf("a second sign-out = %+v, %v", again, err)
	}
	if names := g.reservedSessions(); len(names) != 0 {
		t.Fatalf("scratch sessions left: %v", names)
	}
}

func TestCredentialLoginLiveSignOutOfOneAccountLeavesTheOther(t *testing.T) {
	r := newAccountAddRig(t)
	added := r.start(t, nil)
	if _, err := r.d.SubmitAccountLoginCode(added.ID, []byte("ABCD-1234#WXYZ-5678")); err != nil {
		t.Fatal(err)
	}
	got := r.wait(t, added.ID)
	if got.State != fleet.LoginApproved || got.AccountID == "" {
		t.Fatalf("add = %+v", got)
	}
	// The machine's own sign-in too, in the fixture's terms.
	if err := os.WriteFile(r.marker("signed-in"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ownBefore, err := os.ReadFile(r.defaultSignIn)
	if err != nil {
		t.Fatal(err)
	}

	var fe *fleet.Error
	if _, err := signOut(t, r.d, "", true); !errors.As(err, &fe) || fe.Reason != fleet.ReasonAccountRequired {
		t.Fatalf("a sign-out naming no account of two = %v", err)
	}
	out, err := signOut(t, r.d, got.AccountID, true)
	if err != nil {
		t.Fatalf("sign-out: %v", err)
	}
	if !out.Removed || out.State != fleet.LoginSignedOut || out.AccountID != got.AccountID ||
		out.Account == nil || out.Account.Email != "second@example.invalid" {
		t.Fatalf("answer = %+v", out)
	}
	ownAfter, err := os.ReadFile(r.defaultSignIn)
	if err != nil || !bytes.Equal(ownBefore, ownAfter) || !r.exists(r.marker("signed-in")) {
		t.Fatalf("the machine's own sign-in changed: %v", err)
	}
	list, err := r.d.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if a.ID == got.AccountID && a.State != fleet.AccountSignInRequired {
			t.Errorf("the signed-out account reads %q", a.State)
		}
	}
}
