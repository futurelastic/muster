package tmux

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/accountfolder"
	"github.com/futurelastic/muster/internal/driver"
)

// The revoking sign-out of the terminal runtime (muster #628): the CLI's own
// sign-out, run for one account in the context its sessions run in.
//
// # What it costs
//
// The CLI's sign-out revokes the login at the provider, so every machine the
// login was issued to loses it, and nothing here can undo that. So nothing is
// run without the caller's confirmation and a named account, and this file is
// the only one in the package that spells the subcommand (a static test holds
// that). Removing an account from this machine without revoking it is a
// different action (#796).
//
// # What "signed out" means
//
// The CLI saying it is done is not proof. The call answers signed-out only when
// the runtime then reads nobody signed in AND a throwaway headless run in the
// same context is refused. A status that cannot be read, or a run that could
// not be made, is an unknown outcome and never "signed out".
//
// # What it leaves alone
//
// No session is moved or closed: a session on the account keeps running until
// the provider refuses it. The CLI's own words are never returned or logged.

// signOutTimeout bounds the sign-out run.
const signOutTimeout = 60 * time.Second

// signOutDone is what the CLI was measured to print, alone, when the sign-out
// went through (2.1.358). Anything else, a warning beside it included, is read
// as not confirmed.
const signOutDone = "Successfully logged out from your Anthropic account."

var _ driver.CredentialRevoker = (*Driver)(nil)

// signOutArgv is the argv of the CLI's own sign-out. Built only here.
func (d *Driver) signOutArgv() []string {
	return []string{d.agentProgram, "auth", "logout"}
}

// withStderr runs argv with its error output joined to its output, so a warning
// the CLI prints there is read along with what it says it did.
func withStderr(argv []string) []string {
	return append([]string{"/bin/sh", "-c", `exec "$@" 2>&1`, "muster-signin"}, argv...)
}

// errSignOutUnconfirmed refuses a sign-out nobody confirmed.
func (d *Driver) errSignOutUnconfirmed() error {
	return &fleet.Error{Kind: fleet.ErrorInvalid, Reason: fleet.ReasonConfirmRevokeRequired, Machine: d.machine,
		Message: "signing out revokes the login at the provider, and every machine it was issued to loses it; " +
			"ask for it with confirmRevoke=true"}
}

// errSigningOut refuses a sign-in while a sign-out is running.
func (d *Driver) errSigningOut() error {
	return &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine,
		Message: "a sign-out or a remove of an account is running; try again when it has answered"}
}

// pickAccount is the account a sign-out is for. It never guesses between two.
func (d *Driver) pickAccount(held []heldAccount, id string) (heldAccount, error) {
	if id == "" {
		switch len(held) {
		case 1:
			return held[0], nil
		case 0:
			return heldAccount{}, &fleet.Error{Kind: fleet.ErrorNotFound, Reason: fleet.ReasonAccountUnknown,
				Machine: d.machine, Message: "this machine holds no account"}
		}
		return heldAccount{}, &fleet.Error{Kind: fleet.ErrorInvalid, Reason: fleet.ReasonAccountRequired,
			Machine: d.machine,
			Message: "this machine holds several accounts; name the one to sign out with account, from the account list"}
	}
	for _, a := range held {
		if a.id == id {
			return a, nil
		}
	}
	return heldAccount{}, &fleet.Error{Kind: fleet.ErrorNotFound, Reason: fleet.ReasonAccountUnknown,
		Machine: d.machine, Message: "this machine holds no account with that id; see the account list"}
}

// claimSignOut takes the one slot that keeps a sign-out, a remove of an account
// (muster #796), a sign-in and an add apart, and returns what gives it back.
// Both ends drop the cached sign-in state, so a read in flight cannot put an
// older answer back.
func (d *Driver) claimSignOut() (func(), error) {
	m := d.signIn()
	m.mu.Lock()
	defer m.mu.Unlock()
	live := func(a *signInAttempt) bool {
		return a != nil && !a.settled && (a.login.State == fleet.LoginProving || d.now().Before(a.deadline))
	}
	switch {
	case m.signingOut:
		return nil, d.errSigningOut()
	case live(m.attempt), live(m.adding):
		return nil, &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine,
			Message: "a sign-in is in progress; finish it or let it expire, then try again"}
	}
	m.signingOut = true
	m.hasCurrent = false
	m.attemptGen++
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.signingOut = false
		m.hasCurrent = false
		m.attemptGen++
	}, nil
}

// signOutContext is the environment of a session on account a, and what turns
// an argv into the command such a session would run it as. No declared token or
// folder reaches it, and none is inherited.
func (d *Driver) signOutContext(a heldAccount) (map[string]string, func([]string) []string, error) {
	if d.accounts == nil {
		// With no account folders there is only the machine's own sign-in, and no
		// default folder to name: it is whatever folder sessions are given.
		env, err := d.signInEnv()
		if err != nil {
			return nil, nil, err
		}
		own := make(map[string]string, len(env))
		for k, v := range env {
			own[k] = v
		}
		prefix := []string{"env"}
		for _, name := range tokenVars {
			delete(own, name)
			prefix = append(prefix, "-u", name)
		}
		prefix = append(prefix, "--")
		return own, func(argv []string) []string {
			return append(append([]string(nil), prefix...), argv...)
		}, nil
	}
	env, err := d.provisionSessionEnv(fleet.SessionSpec{}, "", true)
	if err != nil {
		return nil, nil, err
	}
	prefix := d.accountCommand(accountBinding{id: a.id, folder: a.folder})
	if a.folder != "" {
		env = inFolder(env, a.folder)
		// The folder goes on the command as well as in the staged file: a shell
		// that lost the file must not sign out the machine's own account.
		prefix = append(prefix, configDirVar+"="+a.folder)
	}
	return env, func(argv []string) []string {
		return append(append([]string(nil), prefix...), argv...)
	}, nil
}

// storedLoginKind is what kind of login account a's stored sign-in is. The
// runtime reads a token handed over by the environment as another method, so
// the subscription sign-in is interactive unless its file shows it cannot renew
// itself.
func (d *Driver) storedLoginKind(a heldAccount) fleet.LoginKind {
	dir := a.folder
	if dir == "" {
		dir = d.accounts.ConfigDir()
	}
	if dir == "" {
		return fleet.LoginKindInteractive
	}
	raw, err := accountfolder.ReadStateFile(accountfolder.SignInFileIn(dir), a.folder == "")
	defer zeroBytes(raw)
	if err != nil {
		return fleet.LoginKindInteractive
	}
	var stored struct {
		OAuth *struct {
			RefreshToken string `json:"refreshToken"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(raw, &stored) == nil && stored.OAuth != nil && stored.OAuth.RefreshToken == "" {
		return fleet.LoginKindLongLivedToken
	}
	return fleet.LoginKindInteractive
}

// signedOutProof is what the headless run after a sign-out showed.
type signedOutProof int

const (
	proofUnknown  signedOutProof = iota // it could not be made
	proofRefused                        // a new session is not signed in
	proofAnswered                       // a new session still answered
)

// proveSignedOut runs the proof in the signed-out account's context.
func (d *Driver) proveSignedOut(ctx context.Context, env map[string]string, command []string) signedOutProof {
	out, rc, err := d.runInContext(ctx, command, env, proofTimeout)
	switch {
	case err != nil:
		return proofUnknown
	case rc == 0 && len(strings.TrimSpace(string(out))) > 0:
		return proofAnswered
	case rc == 0 || rc >= 126:
		// Nothing said, or the program could not be run or was killed.
		return proofUnknown
	}
	return proofRefused
}

// RevokeLogin implements driver.CredentialRevoker.
func (d *Driver) RevokeLogin(ctx context.Context, provider string, req driver.RevokeRequest) (fleet.CredentialRemoval, string, error) {
	var none fleet.CredentialRemoval
	if provider != signInProvider {
		return none, "", d.errInvalidProvider(provider)
	}
	if !d.canSignIn() {
		return none, "", d.errUnsupportedSignIn()
	}
	if !req.Confirmed {
		return none, "", d.errSignOutUnconfirmed()
	}
	// A caller that goes away must not stop a sign-out halfway; every step below
	// has a deadline of its own.
	ctx = context.WithoutCancel(ctx)

	held, err := d.heldAccounts()
	if err != nil {
		return none, "", err
	}
	a, err := d.pickAccount(held, req.Account)
	if err != nil {
		return none, "", err
	}
	out := fleet.CredentialRemoval{Provider: signInProvider, Kind: fleet.CredentialSubscription, AccountID: a.id}
	if err := d.guardServerStart(ctx); err != nil {
		return out, a.digest, err
	}
	if a.folder != "" {
		if err := d.guardAccountSignOut(ctx); err != nil {
			return out, a.digest, err
		}
	}
	d.sweepSignInSessions(ctx, d.signIn())
	release, err := d.claimSignOut()
	if err != nil {
		return out, a.digest, err
	}
	defer release()

	env, command, err := d.signOutContext(a)
	if err != nil {
		return out, a.digest, &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: d.machine,
			Message: "the session environment could not be prepared, so nothing was signed out"}
	}
	before, _, err := d.readAuthStatusFrom(ctx, command(d.statusArgv()), env)
	switch {
	case err != nil:
		return out, a.digest, &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true, Machine: d.machine,
			Message: "the runtime did not answer a status read, so nothing was signed out"}
	case !before.LoggedIn:
		out.State = fleet.LoginSignedOut
		out.Reason = "nobody was signed in, so nothing was revoked"
		out.StillSignedInBy = d.declaredTokens(a)
		return out, a.digest, nil
	case !before.isSubscription():
		return out, a.digest, &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine,
			Message: "the runtime reads signed in with " + before.method() +
				", not a subscription sign-in, so nothing was signed out"}
	}
	out.Account = accountFromStatus(before)
	out.LoginKind = d.storedLoginKind(a)
	countCtx, cancel := d.bounded(ctx)
	if counts, err := d.sessionsPerAccount(countCtx, held); err == nil {
		n := counts[a.id]
		out.Sessions = &n
	}
	cancel()

	answer, rc, runErr := d.runInContext(ctx, command(withStderr(d.signOutArgv())), env, signOutTimeout)
	out.Revocation = fleet.RevocationUnconfirmed
	if runErr == nil && rc == 0 && strings.TrimSpace(string(answer)) == signOutDone {
		out.Revocation = fleet.RevocationConfirmed
	}

	// Proved whatever the run answered: a run that failed or timed out may still
	// have signed out.
	unknown := &fleet.Error{Kind: fleet.ErrorUnreachable, Reason: fleet.ReasonOutcomeUnknown, Machine: d.machine,
		Message: "the sign-out was run, but whether the account is signed out could not be proved; " +
			"read the account list before doing it again"}
	after, _, err := d.readAuthStatusFrom(ctx, command(d.statusArgv()), env)
	switch {
	case err != nil:
		return out, a.digest, unknown
	case after.LoggedIn && after.isSubscription():
		// Whatever the run said, the sign-in it was to revoke is still here.
		out.State, out.Revocation = fleet.LoginFailed, fleet.RevocationUnconfirmed
		out.Reason = "the runtime still reads signed in, so the sign-in was not removed"
		return out, a.digest, nil
	case after.LoggedIn:
		out.Removed = true
		out.State = fleet.LoginShadowed
		out.Reason = "the subscription sign-in is gone, but the runtime still reads signed in with " + after.method()
	default:
		switch d.proveSignedOut(ctx, env, command(d.proofArgv())) {
		case proofRefused:
			out.Removed = true
			out.State = fleet.LoginSignedOut
		case proofAnswered:
			out.State, out.Revocation = fleet.LoginFailed, fleet.RevocationUnconfirmed
			out.Reason = "a new session still answered, so the account is not signed out"
			return out, a.digest, nil
		default:
			return out, a.digest, unknown
		}
	}
	if out.Revocation == fleet.RevocationUnconfirmed {
		if out.Reason != "" {
			out.Reason += "; "
		}
		out.Reason += "the runtime did not say the provider confirmed the revocation, so the login may still work " +
			"until it is revoked there"
	}
	out.StillSignedInBy = d.declaredTokens(a)
	return out, a.digest, nil
}

// declaredTokens names the variables through which the machine's declared
// environment still signs in a session that names no account: no sign-out
// touches them. None for an account folder, whose sessions are handed none.
func (d *Driver) declaredTokens(a heldAccount) []string {
	if a.folder != "" {
		return nil
	}
	declared, err := d.signInEnv()
	if err != nil {
		return nil
	}
	var names []string
	for _, name := range tokenVars {
		if _, ok := declared[name]; ok {
			names = append(names, name)
		}
	}
	return names
}
