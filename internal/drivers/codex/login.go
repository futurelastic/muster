package codex

import (
	"context"
	"errors"
	"net/url"
	"os/exec"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
)

// Signing in (ADR 901 § 1): a new seat, a server on it with no thread, and a device
// code a person types on another device. The seat enters the register only when the
// server names the account. Every other end of an attempt removes it.
//
// No model turn is spent, so an account at its limit can still be signed in. An
// address that already has seats gets one more.

// deviceCodeHint is what a person most often has to change. The setting is off by
// default, the provider's page is what refuses, and the server does not say so.
const deviceCodeHint = "; start again, and if the provider's page refused the code, allow device-code sign-in " +
	"in the account's security settings first (it is off by default)"

// attempt is one sign-in. login, startErr and settled are under Driver.mu.
type attempt struct {
	id    string
	seat  string
	added func(digest string)
	// started is closed once the code is there, or the attempt could not start.
	started  chan struct{}
	startErr error
	login    fleet.CredentialLogin
	settled  bool
	// loginID is the server's own id for it.
	loginID string
}

func (d *Driver) fail(kind fleet.ErrorKind, retryable bool, message string) error {
	return &fleet.Error{Kind: kind, Machine: d.machine, Retryable: retryable, Message: message}
}

// StartAccountLogin implements driver.AccountAdder.
func (d *Driver) StartAccountLogin(added func(digest string)) (fleet.CredentialLogin, error) {
	var none fleet.CredentialLogin
	if f := d.candidate.checkPackage(d.pkg); f != nil {
		return none, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine, Reason: fleet.ReasonRuntimeUnavailable,
			Message: "an account cannot be signed in to the codex runtime: " + f.Problem}
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return none, d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
	}
	if d.removing {
		d.mu.Unlock()
		return none, d.fail(fleet.ErrorConflict, true, "an account is being removed; try again when the remove has answered")
	}
	if a := d.attempt; a != nil && !a.settled {
		d.mu.Unlock()
		<-a.started
		d.mu.Lock()
		defer d.mu.Unlock()
		return a.login, a.startErr
	}
	a := &attempt{id: newSeatID(), seat: newSeatID(), added: added, started: make(chan struct{})}
	d.attempt = a
	d.wg.Add(1)
	d.mu.Unlock()

	srv, login, err := d.startAttempt(a)
	d.mu.Lock()
	defer d.mu.Unlock()
	defer close(a.started)
	if err != nil {
		a.settled, a.startErr = true, err
		d.attempt = nil
		d.wg.Done()
		return none, err
	}
	a.login = login
	go func() {
		defer d.wg.Done()
		d.follow(a, srv, *login.ExpiresAt)
	}()
	return login, nil
}

// startAttempt makes the seat, starts the server and asks for the code. An error
// leaves neither.
func (d *Driver) startAttempt(a *attempt) (*server, fleet.CredentialLogin, error) {
	var none fleet.CredentialLogin
	repairModes(d.stateDir)
	dir := d.seats.seatDir(a.seat)
	err := makeSeat(dir)
	if err == nil {
		err = writeSettings(dir, "", d.candidate)
	}
	if err != nil {
		d.logf("codex: a new signed-in home could not be made: %s", logtext.Text(bareCause(err), logMax))
		d.seats.removeSeat(context.WithoutCancel(d.ctx), a.seat)
		return nil, none, d.fail(fleet.ErrorUnreachable, false, "a home for the new sign-in could not be made")
	}
	ctx, cancel := context.WithTimeout(d.ctx, d.limits.start)
	defer cancel()
	srv, err := startServer(ctx, d.pkg, dir, d.limits.stop, d.candidate)
	if err != nil {
		d.seats.removeSeat(context.WithoutCancel(d.ctx), a.seat)
		return nil, none, d.startRefusal(err)
	}
	var code struct {
		LoginID         string `json:"loginId"`
		VerificationURL string `json:"verificationUrl"`
		UserCode        string `json:"userCode"`
	}
	err = srv.call(ctx, "account/login/start", map[string]string{"type": "chatgptDeviceCode"}, &code)
	if err == nil && (code.LoginID == "" || !isPageAddress(code.VerificationURL) || !isUserCode(code.UserCode)) {
		err = errNoCode
	}
	if err != nil {
		d.discard(a, srv)
		return nil, none, d.startRefusal(err)
	}
	a.loginID = code.LoginID
	expires := d.now().UTC().Add(d.limits.lifetime)
	return srv, fleet.CredentialLogin{ID: a.id, State: fleet.LoginPending, URL: code.VerificationURL,
		Code: code.UserCode, ExpiresAt: &expires}, nil
}

var errNoCode = errors.New("the server gave no usable address and code")

// startRefusal turns why there is no code into an answer. The server's own words
// stay here: they can hold an address or a path.
func (d *Driver) startRefusal(err error) error {
	var refused *rpcError
	var exe *exec.Error
	switch {
	case d.ctx.Err() != nil:
		return d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
	case errors.Is(err, errServerVersion):
		return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine, Reason: fleet.ReasonRuntimeUnavailable,
			Message: "the codex server did not say it is version " + d.candidate.runs() + ", the only one this service runs"}
	case errors.As(err, &refused) && strings.Contains(refused.Message, "device code login is not enabled"):
		return d.fail(fleet.ErrorConflict, false, "the provider offers no device-code sign-in here")
	case errors.As(err, &refused):
		return d.fail(fleet.ErrorUnreachable, true, "the codex server could not get a sign-in code; the provider may not be reachable from this machine")
	case errors.Is(err, context.DeadlineExceeded):
		return d.fail(fleet.ErrorUnreachable, true, "the codex server gave no sign-in code in time")
	case errors.As(err, &exe), errors.Is(err, errServerGone):
		return d.fail(fleet.ErrorUnreachable, false, "the codex server could not be started; check that the package is the one for this machine")
	}
	d.logf("codex: a sign-in could not be started: %s", logtext.Text(bareCause(err), logMax))
	return d.fail(fleet.ErrorUnreachable, true, "the codex server could not be asked for a sign-in code")
}

func isPageAddress(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && len(s) <= 2048
}

func isUserCode(s string) bool { return s != "" && len(s) <= 64 && clip(s, 64) == s }

// follow waits for the end of an attempt and settles it. The seat is in the
// register, or gone, before the outcome can be read.
func (d *Driver) follow(a *attempt, srv *server, expires time.Time) {
	out, digest := d.outcome(a, srv, expires)
	if out.State == fleet.LoginApproved && a.added != nil {
		a.added(digest)
	}
	out.ID, out.ExpiresAt = a.id, &expires
	d.mu.Lock()
	defer d.mu.Unlock()
	a.login, a.settled = out, true
}

func (d *Driver) outcome(a *attempt, srv *server, expires time.Time) (fleet.CredentialLogin, string) {
	end := func(state fleet.CredentialLoginState, reason string) (fleet.CredentialLogin, string) {
		d.discard(a, srv)
		return fleet.CredentialLogin{State: state, Reason: reason}, ""
	}
	done, stopped := d.await(a, srv)
	switch {
	case stopped != "":
		return end(fleet.LoginFailed, stopped)
	case done == nil, !done.Success && (strings.Contains(done.Error, "timed out") || !d.now().Before(expires)):
		return end(fleet.LoginExpired, "nobody entered the code in time"+deviceCodeHint)
	case !done.Success:
		return end(fleet.LoginFailed, "Codex reported that the sign-in did not complete"+deviceCodeHint)
	}

	d.mu.Lock()
	a.login.State, a.login.URL, a.login.Code = fleet.LoginProving, "", ""
	d.mu.Unlock()
	who, reason := d.nameAccount(srv)
	if reason != "" {
		return end(fleet.LoginFailed, reason)
	}
	// Without a sign-in there was nothing to ask on, so the first one's server is asked
	// for the models before it stops (muster #998).
	d.mu.Lock()
	owed := !d.fromThisRun()
	d.mu.Unlock()
	if owed {
		if err := d.readList(d.ctx, srv.conn); err != nil && d.ctx.Err() == nil {
			d.listNotRead(err)
		}
	}
	// From here the server is gone: it writes nothing more into the seat.
	srv.stop(d.limits.stop)
	dir := d.seats.seatDir(a.seat)
	reason = "the sign-in was completed and its home could not be prepared, so no account was added"
	// The end of the service does not stop this: no session has filled the seat, and the
	// person's sign-in would be lost.
	ctx := context.WithoutCancel(d.ctx)
	err := emptySeat(ctx, dir, d.seats.remove)
	if err == nil && lookAtSignIn(dir) != signInThere {
		err = errors.New("the server left no sign-in file that is this user's alone")
		reason = "the sign-in was completed and was not stored in its home, so no account was added"
	}
	var account string
	if err == nil {
		account, err = d.seats.add(a.seat, who, d.now().UTC())
	}
	if err != nil {
		d.logf("codex: a completed sign-in was dropped: %s", logtext.Text(bareCause(err), logMax))
		d.seats.removeSeat(context.WithoutCancel(d.ctx), a.seat)
		return fleet.CredentialLogin{State: fleet.LoginFailed, Reason: reason}, ""
	}
	return fleet.CredentialLogin{State: fleet.LoginApproved, AccountID: account, Account: credentialAccount(who.Email, who.Plan)}, account
}

// await is how the attempt ended: the server's notice about it, nil when the time
// ran out, or why nothing more can come.
func (d *Driver) await(a *attempt, srv *server) (done *loginCompleted, stopped string) {
	t := time.NewTimer(d.limits.lifetime + d.limits.grace)
	defer t.Stop()
	for {
		select {
		case c := <-srv.signedIn:
			if c.LoginID == a.loginID {
				return &c, ""
			}
		case <-srv.done:
			// It may have said so just before it ended; then it is asked for the
			// account, cannot answer, and the attempt fails there.
			return nil, "the codex server stopped before the sign-in was completed"
		case <-d.ctx.Done():
			return nil, "the service stopped before the sign-in was completed"
		case <-t.C:
			return nil, ""
		}
	}
}

// nameAccount asks the server who signed in, or answers why the attempt fails. A
// question that fails is asked again: it means "not known", never "nobody".
func (d *Driver) nameAccount(srv *server) (who, string) {
	ctx, cancel := context.WithTimeout(d.ctx, d.limits.name)
	defer cancel()
	for {
		a, named, other, err := srv.readAccount(ctx)
		switch {
		case err != nil:
		case other:
			return who{}, "Codex reported a sign-in that is not a ChatGPT plan, so no account was added"
		case !named:
			return who{}, "Codex named no account after the sign-in, so none was added"
		case a.Email == "":
			return who{}, "Codex named no address for the account, so it cannot be told from the others and was not added"
		default:
			return a, ""
		}
		select {
		case <-ctx.Done():
		case <-srv.done:
		case <-time.After(d.limits.retry):
			continue
		}
		return who{}, "Codex could not say which account was signed in, so none was added"
	}
}

// discard ends an attempt that added nothing: signed out as far as the server can
// still do it, so that no sign-in is left at the provider, then stopped and removed.
func (d *Driver) discard(a *attempt, srv *server) {
	ctx, cancel := context.WithTimeout(context.Background(), d.limits.logout)
	defer cancel()
	// This also cancels a code nobody has entered yet.
	_ = srv.call(ctx, "account/logout", nil, nil)
	srv.stop(d.limits.stop)
	d.seats.removeSeat(context.WithoutCancel(d.ctx), a.seat)
}

// AccountLoginStatus implements driver.AccountAdder.
func (d *Driver) AccountLoginStatus(id string) (fleet.CredentialLogin, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if a := d.attempt; a != nil && a.id == id && a.login.ID != "" {
		return a.login, nil
	}
	return fleet.CredentialLogin{}, d.fail(fleet.ErrorNotFound, false, "no sign-in attempt with this id is known")
}

// SubmitAccountLoginCode implements driver.AccountAdder. The person types the code on
// the provider's page and none comes back.
func (d *Driver) SubmitAccountLoginCode(id string, code []byte) (fleet.CredentialLogin, error) {
	clear(code)
	if _, err := d.AccountLoginStatus(id); err != nil {
		return fleet.CredentialLogin{}, err
	}
	return fleet.CredentialLogin{}, d.fail(fleet.ErrorConflict, false,
		"this sign-in takes no code back: type the code it shows on the page it names, and read the attempt until it ends")
}

var _ driver.AccountAdder = (*Driver)(nil)
