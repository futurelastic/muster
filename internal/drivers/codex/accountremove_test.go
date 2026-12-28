//go:build !windows

package codex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #796: removing an account of the Codex runtime, with real seats and a
// real register, signed in to through the stand-in server.

func removeAccountOf(d *Driver, id string, req driver.AccountRemoveRequest) (fleet.AccountRemoval, string, error) {
	return d.RemoveAccount(context.Background(), id, req)
}

func recordsOf(d *Driver, account string) []seatRecord {
	var out []seatRecord
	for _, s := range d.seats.view().Seats {
		if s.Account == account {
			out = append(out, s)
		}
	}
	return out
}

func signInFile(d *Driver, seat string) string {
	return filepath.Join(d.seats.seatDir(seat), codexName, signInName)
}

func TestRemoveAccount_EverySeatGoesAndNoOtherChanges(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	one := addAccount(t, r, d, "one@example.test")
	addAccount(t, r, d, "one@example.test")
	two := addAccount(t, r, d, "two@example.test")
	kept, err := os.ReadFile(signInFile(d, recordsOf(d, two)[0].ID))
	must(t, err)
	gone := recordsOf(d, one)

	_, _, err = removeAccountOf(d, one, driver.AccountRemoveRequest{})
	if _, reason, _ := kindOf(err); reason != fleet.ReasonNewDefaultRequired {
		t.Fatalf("removing the default: %v", err)
	}
	out, digest, err := removeAccountOf(d, one, driver.AccountRemoveRequest{NewDefault: two})
	must(t, err)
	if !out.Removed || out.ID != one || out.Default != two || digest != one {
		t.Errorf("answer %+v, digest %q", out, digest)
	}
	for _, s := range gone {
		if _, err := os.Lstat(d.seats.seatDir(s.ID)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("seat %s is still there: %v", s.ID, err)
		}
	}
	if now, err := os.ReadFile(signInFile(d, recordsOf(d, two)[0].ID)); err != nil || string(now) != string(kept) {
		t.Errorf("the other account's sign-in changed: %v", err)
	}
	list, err := d.Accounts(context.Background())
	must(t, err)
	if len(list) != 1 || list[0].ID != two || !list[0].Default {
		t.Errorf("list: %+v", list)
	}
	_, _, err = removeAccountOf(d, one, driver.AccountRemoveRequest{})
	if kind, reason, _ := kindOf(err); kind != fleet.ErrorNotFound || reason != fleet.ReasonAccountUnknown {
		t.Errorf("removing it again: %v", err)
	}
	noServersLeft(t, r)
}

func TestRemoveAccount_RefusedWhileASeatIsHeldOrKept(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	one := addAccount(t, r, d, "one@example.test")
	seat, err := d.seats.take("a-session-key", "")
	must(t, err)

	_, digest, err := removeAccountOf(d, one, driver.AccountRemoveRequest{NoDefault: true})
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorConflict || fe.Reason != fleet.ReasonAccountInUse ||
		len(fe.Sessions) != 1 || fe.Sessions[0].ID != "a-session-key" || digest != one {
		t.Fatalf("remove with a held seat: %v, %+v, %q", err, fe, digest)
	}
	if _, err := os.Stat(signInFile(d, seat.ID)); err != nil {
		t.Errorf("a refused remove took the sign-in: %v", err)
	}

	// Kept back, with nobody holding it: still not removed.
	must(t, d.seats.update(func(doc *registerDoc) error {
		s := doc.seat(seat.ID)
		s.Holder, s.State = "", seatNotSettled
		return nil
	}))
	_, _, err = removeAccountOf(d, one, driver.AccountRemoveRequest{NoDefault: true})
	if kind, _, retry := kindOf(err); kind != fleet.ErrorConflict || !retry {
		t.Errorf("remove with a seat kept back: %v", err)
	}
}

func TestRemoveAccount_NoDefaultStaysUntilOneIsNamed(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	one := addAccount(t, r, d, "one@example.test")
	two := addAccount(t, r, d, "two@example.test")

	out, _, err := removeAccountOf(d, one, driver.AccountRemoveRequest{NoDefault: true})
	must(t, err)
	if out.Default != "" {
		t.Errorf("answer: %+v", out)
	}
	// One account left is not a default by being alone.
	doc := d.seats.view()
	if got := doc.defaultAccount(); got != "" {
		t.Errorf("default = %q", got)
	}
	_, err = d.seats.take("k", "")
	if _, reason, _ := kindOf(err); reason != fleet.ReasonSignInRequired {
		t.Errorf("a create with no default: %v", err)
	}
	_, err = d.SetDefaultAccount(context.Background(), two)
	must(t, err)
	if doc := d.seats.view(); doc.defaultAccount() != two {
		t.Error("naming a default did not take")
	}
}

func TestRemoveAccount_NotBesideASignIn(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	one := addAccount(t, r, d, "one@example.test")
	l, err := d.StartAccountLogin(nil)
	must(t, err)
	_, _, err = removeAccountOf(d, one, driver.AccountRemoveRequest{NoDefault: true})
	if kind, _, retry := kindOf(err); kind != fleet.ErrorConflict || !retry {
		t.Errorf("remove beside a sign-in: %v", err)
	}
	r.act(actApprove + "one@example.test")
	finish(t, d, l.ID)

	d.mu.Lock()
	d.removing = true
	d.mu.Unlock()
	_, err = d.StartAccountLogin(nil)
	if kind, _, _ := kindOf(err); kind != fleet.ErrorConflict {
		t.Errorf("a sign-in beside a remove: %v", err)
	}
}

func TestRemoveAccount_ARealSessionIsNamed(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	one := addAccount(t, r, d, "one@example.test")
	s := mustCreate(t, d, in(t.TempDir()))

	_, _, err := removeAccountOf(d, one, driver.AccountRemoveRequest{NoDefault: true})
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Reason != fleet.ReasonAccountInUse || len(fe.Sessions) != 1 || fe.Sessions[0].ID != s.ID || fe.Sessions[0].Name != s.Name {
		t.Fatalf("remove under a session: %v, %+v", err, fe)
	}
	mustClose(t, d, s)
	_, _, err = removeAccountOf(d, one, driver.AccountRemoveRequest{NoDefault: true})
	must(t, err)
}
