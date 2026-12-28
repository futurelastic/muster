package tmux

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The terminal runtime's subscription sign-in (muster #617).
//
// # Why it runs in a session at all
//
// The CLI's own sign-in needs the security context and environment a session
// gets. On a machine where this service runs as a Background launchd job, a
// process started directly by the service is in a different session than the
// one the person's terminal is in, and the CLI's sign-in cannot complete there
// — measured, not assumed, on the substrate this issue came from. So every
// sign-in, status read and proof run is its own throwaway session on this
// driver's own server, exactly as a create is: `guardServerStart` refuses from
// a desktop service, `loginWrap` gives it the sessions' environment, and the
// program is the configured agent program.
//
// # What success means
//
// The CLI exiting 0 is not proof a subscription sign-in works: a key or a
// token in the environment would also carry a login. So `approved` needs two
// things — the runtime reporting `authMethod: claude.ai` with
// `apiProvider: firstParty`, AND a throwaway headless `claude -p` run in that
// same context answering. A login that is not the subscription is `shadowed`
// (or, right after a sign-in, `failed`), and the model's own output is never
// returned.
//
// # What this file never does
//
// It never runs the CLI's `logout`. Signing out revokes the login at the
// provider, so it is a separate route that must be confirmed (credsignout.go,
// muster #628). No argv here, and no string literal in this file, spells that
// subcommand — a static test in this package enforces both.
//
// The code the sign-in page shows a person is the thing that steers the
// approval, so it is never put on an argv, never logged, and never kept in the
// attempt record: it goes from a 0600 file through the multiplexer's buffer
// into the pane, and the buffer and the file are dropped immediately after.

const (
	// reservedSignInPrefix names every scratch session this file starts. It is
	// dropped from listings (tmux.go) and refused as a caller's session name.
	reservedSignInPrefix = "muster-signin-"
	// signInProvider is the only provider this driver signs in (statusline.go's
	// statusLineProvider): a Claude Code subscription is Anthropic.
	signInProvider = statusLineProvider

	signInURLTimeout = 30 * time.Second // POST waits this long for the address
	statusTimeout    = 30 * time.Second
	proofTimeout     = 90 * time.Second
	signInLifetime   = 15 * time.Minute // a pending attempt lives this long
	signInPollGap    = 1500 * time.Millisecond
	currentCacheTTL  = 5 * time.Minute // the id-less GET's result lives this long

	maxSignInCode = 1024
)

// paneDeadFormat is the one query this file makes about a scratch session's
// liveness: whether its program has exited, and with what status. A target the
// multiplexer cannot resolve answers with EMPTY fields, not an error.
const paneDeadFormat = "#{pane_dead}\t#{pane_dead_status}"

// signInURLRe is the one dependency on the CLI's own wording: the address it
// prints for the person to open.
var signInURLRe = regexp.MustCompile(`https://claude\.(ai|com)/\S*oauth/authorize\?\S+`)

var (
	_ driver.CredentialManager     = (*Driver)(nil)
	_ driver.CredentialLoginCoder  = (*Driver)(nil)
	_ driver.CredentialLoginReader = (*Driver)(nil)
)

// signInStatus is what `auth status --json` prints, to the extent this driver
// reads it. The CLI's own shapes were measured on 2.1.354: a signed-in
// subscription reads authMethod "claude.ai" and apiProvider "firstParty"; an
// operator token reads "oauth_token"; an API key reads "api_key" or
// "api_key_helper"; a cloud provider reads "third_party".
type signInStatus struct {
	LoggedIn         bool   `json:"loggedIn"`
	AuthMethod       string `json:"authMethod"`
	APIProvider      string `json:"apiProvider"`
	Email            string `json:"email"`
	SubscriptionType string `json:"subscriptionType"`
}

// isSubscription reports whether the status is the subscription sign-in this
// file manages, as opposed to a key or a token that also carries a login.
func (s signInStatus) isSubscription() bool {
	return s.AuthMethod == "claude.ai" && s.APIProvider == "firstParty"
}

// method names the sign-in method for a person, for a refusal's sentence.
func (s signInStatus) method() string {
	switch {
	case s.AuthMethod != "":
		return s.AuthMethod
	case s.APIProvider != "":
		return s.APIProvider
	default:
		return "an unnamed method"
	}
}

// signInManager is what this driver remembers about sign-in, in memory only. A
// restart forgets it; the first credentials call kills any session a previous
// instance left behind.
type signInManager struct {
	mu sync.Mutex
	// attempt is the one live attempt, if any (one at a time; a second POST
	// returns it).
	attempt *signInAttempt
	// signingOut is true while a revoking sign-out runs (muster #628): no
	// sign-in, add or sign-in proof starts beside it.
	signingOut bool
	// current is the id-less GET's cached answer and when it was reached, and
	// refreshing is true while a shared refresh runs (muster #617 §7: a proof
	// costs quota, so concurrent reads share one).
	current    fleet.CredentialLogin
	currentAt  time.Time
	hasCurrent bool
	refreshing bool
	// attemptGen counts every change of the attempt: one starting and one
	// ending each bump it. A refresh records the generation it began at, and
	// its answer is dropped if the attempt moved while it ran — otherwise a
	// refresh that started before an attempt would cache its older answer for
	// five minutes over the newer one (muster #617 rework 1, item 4).
	attemptGen uint64
	// adding is the one live add of an account (muster #794), if any: a slot of
	// its own, so an add never answers for the machine's own sign-in.
	adding *signInAttempt
	// staged names the folders live adds are signing in to, which the sweep of
	// leftovers passes over.
	staged map[string]bool
	// sweepMu is held through the sweep of leftover sessions, so no session is
	// started while it runs; swept is set once it has, and it guards it.
	sweepMu sync.Mutex
	swept   bool
}

// signInAttempt is one pending sign-in: its scratch session and everything
// known about it so far. Guarded by signInManager.mu.
type signInAttempt struct {
	id       string
	name     string
	pane     string
	url      string
	deadline time.Time
	// login is the answer a poll returns; it moves pending → proving → a
	// terminal state as the watcher resolves.
	login   fleet.CredentialLogin
	settled bool
	// folder is the staging folder an add signs in to, "" for the machine's own
	// sign-in; added is told the account's digest once an add has listed it.
	folder string
	added  func(digest string)
	// record is what the sign-in's wrapper writes just before it starts the
	// CLI (muster #836).
	record string
}

// signIn returns this driver's sign-in manager, allocating it on first use.
func (d *Driver) signIn() *signInManager {
	d.signinOnce.Do(func() { d.signin = &signInManager{} })
	return d.signin
}

// canSignIn reports whether this driver is shaped to run the CLI at all: it
// still builds the CLI's own argv, it is not in bare-exec mode, and it knows
// the program's name. A driver with a caller's own builder cannot promise what
// it starts, so it answers unsupported.
func (d *Driver) canSignIn() bool {
	return d.buildsClaudeArgv && !d.bareExec && d.agentProgram != ""
}

// errUnsupportedSignIn is the refusal a driver that cannot run the CLI gives.
func (d *Driver) errUnsupportedSignIn() error {
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
		Message: "this runtime cannot run the agent CLI in a session, so it cannot sign in a subscription"}
}

// errInvalidProvider is the refusal for a provider this driver does not manage.
func (d *Driver) errInvalidProvider(provider string) error {
	return &fleet.Error{Kind: fleet.ErrorInvalid, Machine: d.machine,
		Message: "this runtime signs in only the \"" + signInProvider + "\" subscription; \"" +
			clipProvider(provider) + "\" is not one it manages"}
}

// clipProvider renders a caller-supplied provider in a sentence: plain id
// characters only, cut short. It adds no quotes.
func clipProvider(s string) string {
	if len(s) > 40 {
		s = s[:40]
	}
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' {
			b = append(b, c)
		}
	}
	return string(b)
}

// signInArgv is the argv that starts the CLI's own sign-in. Built only here.
func (d *Driver) signInArgv() []string {
	return []string{d.agentProgram, "auth", "login", "--claudeai"}
}

// statusArgv is the argv that reads the runtime's own sign-in state as JSON.
func (d *Driver) statusArgv() []string {
	return []string{d.agentProgram, "auth", "status", "--json"}
}

// proofArgv is the throwaway headless run that proves the stored sign-in works
// in the session's own context. Not `--bare`, which would skip the login.
func (d *Driver) proofArgv() []string {
	return []string{d.agentProgram, "-p", "Reply with the single word: ok",
		"--model", "haiku", "--no-session-persistence", "--strict-mcp-config", "--tools", ""}
}

// StartLogin implements driver.CredentialManager. It begins the CLI's own
// sign-in in a scratch session and waits up to signInURLTimeout for the
// address the person must open.
func (d *Driver) StartLogin(provider string) (fleet.CredentialLogin, error) {
	if provider != signInProvider {
		return fleet.CredentialLogin{}, d.errInvalidProvider(provider)
	}
	if !d.canSignIn() {
		return fleet.CredentialLogin{}, d.errUnsupportedSignIn()
	}
	ctx := context.Background()
	if err := d.guardServerStart(ctx); err != nil {
		return fleet.CredentialLogin{}, err
	}
	m := d.signIn()
	d.sweepSignInSessions(ctx, m)

	env, err := d.signInEnv()
	if err != nil {
		return fleet.CredentialLogin{}, &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: d.machine,
			Message: "the session environment could not be prepared"}
	}
	// §4a: what would be injected, not what is declared. A token in the
	// sessions' own environment shadows any attempt to sign in.
	if name, ok := shadowingEnv(env); ok {
		return fleet.CredentialLogin{}, &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine,
			Message: "the sessions' environment already carries " + name +
				", which would shadow a subscription sign-in; remove it first"}
	}
	// §4b: ask the runtime itself. A login that is not the subscription is a
	// conflict, whether it came from the environment, a startup file, a key
	// helper or a cloud provider.
	status, _, err := d.readAuthStatus(ctx, env)
	if err != nil {
		// The answer decides whether a sign-in would be shadowed, so an
		// unreadable one cannot be treated as "signed out": the caller
		// retries rather than being told a sign-in it cannot get.
		return fleet.CredentialLogin{}, &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: d.machine, Retryable: true,
			Message: "the runtime did not answer a status read, so the sign-in was not started"}
	}
	if status.LoggedIn && !status.isSubscription() {
		return fleet.CredentialLogin{}, &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine,
			Message: "the runtime is already signed in with " + status.method() +
				", which would shadow a subscription sign-in"}
	}

	m.mu.Lock()
	if m.signingOut {
		m.mu.Unlock()
		return fleet.CredentialLogin{}, d.errSigningOut()
	}
	if a := m.attempt; a != nil && !a.settled && d.now().Before(a.deadline) {
		out := a.login
		m.mu.Unlock()
		return out, nil
	}
	att := &signInAttempt{
		id:       d.nonce(),
		deadline: d.now().Add(signInLifetime),
	}
	att.name = reservedSignInPrefix + att.id
	att.login = fleet.CredentialLogin{ID: att.id, State: fleet.LoginPending, NeedsCode: true,
		ExpiresAt: timestampPtr(att.deadline)}
	m.attempt = att
	m.hasCurrent = false
	m.attemptGen++
	m.mu.Unlock()

	if err := d.startSignInSession(ctx, att, env); err != nil {
		m.mu.Lock()
		if m.attempt == att {
			m.attempt = nil
		}
		m.attemptGen++
		m.mu.Unlock()
		return fleet.CredentialLogin{}, err
	}
	go d.watchSignIn(att)

	// Wait up to signInURLTimeout for the address the CLI prints.
	if url := d.waitForURL(ctx, att); url != "" {
		m.mu.Lock()
		att.url = url
		att.login.URL = url
		out := att.login
		m.mu.Unlock()
		return out, nil
	}
	// The watcher may have settled the attempt while we waited — a CLI that
	// exits before printing an address resolves it itself. Report what it
	// reached instead of writing a timeout over it.
	m.mu.Lock()
	if att.settled || att.login.State != fleet.LoginPending {
		out := att.login
		m.mu.Unlock()
		return out, nil
	}
	att.settled = true
	att.login.State = fleet.LoginFailed
	att.login.Reason = "the CLI did not print a sign-in address in time"
	att.login.NeedsCode = false
	out := att.login
	m.attemptGen++
	m.mu.Unlock()
	d.killSignInSession(context.Background(), att.name)
	return out, nil
}

// LoginStatus implements driver.CredentialManager. An attempt that has settled
// still answers with its terminal outcome, so a client that submitted the code
// and polls learns `approved`; only an id no attempt carries is not-found.
func (d *Driver) LoginStatus(provider, id string) (fleet.CredentialLogin, error) {
	if provider != signInProvider {
		return fleet.CredentialLogin{}, d.errInvalidProvider(provider)
	}
	m := d.signIn()
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.attempt
	if a == nil || a.id != id {
		return fleet.CredentialLogin{}, &fleet.Error{Kind: fleet.ErrorNotFound, Machine: d.machine,
			Message: "no sign-in attempt \"" + clipProvider(id) + "\" is in progress"}
	}
	return a.login, nil
}

// SubmitLoginCode implements driver.CredentialLoginCoder. It validates the
// code, then pastes it unbracketed into the attempt's pane and presses Enter.
// The answer is the attempt, still pending: the client polls.
func (d *Driver) SubmitLoginCode(provider, id string, code []byte) (fleet.CredentialLogin, error) {
	defer zeroBytes(code)
	if provider != signInProvider {
		return fleet.CredentialLogin{}, d.errInvalidProvider(provider)
	}
	return d.submitCode(id, code, func(m *signInManager) *signInAttempt { return m.attempt })
}

// submitCode hands code to the attempt slot names, if it carries id.
func (d *Driver) submitCode(id string, code []byte, slot func(*signInManager) *signInAttempt) (fleet.CredentialLogin, error) {
	if err := validateSignInCode(code); err != nil {
		return fleet.CredentialLogin{}, err
	}
	m := d.signIn()
	m.mu.Lock()
	a := slot(m)
	switch {
	case a == nil || a.id != id:
		m.mu.Unlock()
		return fleet.CredentialLogin{}, &fleet.Error{Kind: fleet.ErrorNotFound, Machine: d.machine,
			Message: "no sign-in attempt \"" + clipProvider(id) + "\" is in progress"}
	case a.settled || a.login.State != fleet.LoginPending:
		m.mu.Unlock()
		return fleet.CredentialLogin{}, &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine,
			Message: "the sign-in attempt is no longer waiting for a code"}
	}
	pane := a.pane
	out := a.login
	m.mu.Unlock()

	if pane == "" {
		return fleet.CredentialLogin{}, &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: d.machine, Retryable: true,
			Message: "the sign-in session is not ready for a code yet"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), d.deadline)
	defer cancel()
	if err := d.deliverCode(ctx, pane, code); err != nil {
		if isUnanswered(err) {
			// muster #828: it may have reached the sign-in session, or still may.
			return fleet.CredentialLogin{}, err
		}
		return fleet.CredentialLogin{}, &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: d.machine, Retryable: true,
			Message: "the code could not be delivered to the sign-in session"}
	}
	return out, nil
}

// CurrentLogin implements driver.CredentialLoginReader. It never waits for a
// proof (muster #617 §7): a live attempt answers itself, a fresh cached result
// answers itself, and otherwise it starts one shared refresh and answers
// proving.
func (d *Driver) CurrentLogin(provider string) (fleet.CredentialLogin, error) {
	if provider != signInProvider {
		return fleet.CredentialLogin{}, d.errInvalidProvider(provider)
	}
	if !d.canSignIn() {
		return fleet.CredentialLogin{}, d.errUnsupportedSignIn()
	}
	ctx := context.Background()
	if err := d.guardServerStart(ctx); err != nil {
		return fleet.CredentialLogin{}, err
	}
	m := d.signIn()
	d.sweepSignInSessions(ctx, m)

	m.mu.Lock()
	if a := m.attempt; a != nil && !a.settled && d.now().Before(a.deadline) {
		out := a.login
		m.mu.Unlock()
		return out, nil
	}
	if m.hasCurrent && d.now().Sub(m.currentAt) < currentCacheTTL {
		out := m.current
		m.mu.Unlock()
		return out, nil
	}
	if m.refreshing || m.signingOut {
		// A proof run beside a sign-out could write the sign-in back.
		m.mu.Unlock()
		return fleet.CredentialLogin{State: fleet.LoginProving}, nil
	}
	m.refreshing = true
	gen := m.attemptGen
	m.mu.Unlock()

	go d.refreshCurrent(gen)
	return fleet.CredentialLogin{State: fleet.LoginProving}, nil
}

// refreshCurrent runs one id-less status-then-proof pass and caches the result.
// gen is the attempt generation the pass was started against: if the attempt
// started or ended while the pass ran, its answer is older than the attempt's,
// so it is dropped rather than cached (muster #617 rework 1, item 4). The
// refresh flag is cleared either way.
func (d *Driver) refreshCurrent(gen uint64) {
	ctx := context.Background()
	out := d.probeCurrent(ctx)
	m := d.signIn()
	m.mu.Lock()
	if m.attemptGen == gen {
		m.current = out
		m.currentAt = d.now()
		m.hasCurrent = true
	}
	m.refreshing = false
	m.mu.Unlock()
}

// probeCurrent reads the runtime's own sign-in and, for a subscription, proves
// it. Never returned before it is done, so the model's output never leaks.
func (d *Driver) probeCurrent(ctx context.Context) fleet.CredentialLogin {
	env, err := d.signInEnv()
	if err != nil {
		return fleet.CredentialLogin{State: fleet.LoginFailed, Reason: "the session environment could not be prepared"}
	}
	status, _, err := d.readAuthStatus(ctx, env)
	if err != nil {
		return fleet.CredentialLogin{State: fleet.LoginFailed, Reason: "the runtime did not answer a status read"}
	}
	out, needsProof := classifyStatus(status)
	if !needsProof {
		return out
	}
	return d.proveStatus(ctx, status, env)
}

// classifyStatus maps one measured `auth status` answer to the login it implies,
// and says whether the subscription path still owes a proof. It reads only the
// runtime's own fields, so a shape the CLI adds later defaults to shadowed rather
// than being mistaken for the subscription.
func classifyStatus(status signInStatus) (fleet.CredentialLogin, bool) {
	switch {
	case !status.LoggedIn:
		return fleet.CredentialLogin{State: fleet.LoginSignedOut}, false
	case !status.isSubscription():
		return fleet.CredentialLogin{State: fleet.LoginShadowed, AuthMethod: status.method()}, false
	}
	return fleet.CredentialLogin{State: fleet.LoginApproved, Account: accountFromStatus(status)}, true
}

// proveStatus runs the proof against a subscription status and packs the
// answer. It never returns the model's text.
func (d *Driver) proveStatus(ctx context.Context, status signInStatus, env map[string]string) fleet.CredentialLogin {
	out := fleet.CredentialLogin{State: fleet.LoginApproved}
	out.Account = accountFromStatus(status)
	proof := d.runProof(ctx, env)
	out.Proof = proof
	if proof.State != fleet.ProofPassed {
		out.State = fleet.LoginFailed
		out.Reason = "the sign-in is stored but the proof session did not answer"
		out.Account = nil
	}
	return out
}

// signInEnv is the environment every sign-in, status and proof run gets: the
// same provisioned environment a session receives, read fresh on each call.
func (d *Driver) signInEnv() (map[string]string, error) {
	return d.provisionSessionEnv(fleet.SessionSpec{}, "", false)
}

// accountFromStatus turns the status's account fields into the fleet type, or
// nil when the runtime named no account.
func accountFromStatus(status signInStatus) *fleet.RuntimeCredentialAccount {
	if status.Email == "" && status.SubscriptionType == "" {
		return nil
	}
	acct := &fleet.RuntimeCredentialAccount{Email: status.Email}
	if status.SubscriptionType != "" {
		plan := status.SubscriptionType
		acct.Plan = &plan
	}
	return acct
}

// readAuthStatus runs `auth status --json` in the sessions' context and parses
// it. It reads stdout whatever the exit code: a signed-out run exits 1 with a
// parseable body, and that is a valid answer, not an error.
func (d *Driver) readAuthStatus(ctx context.Context, env map[string]string) (signInStatus, int, error) {
	return d.readAuthStatusFrom(ctx, d.statusArgv(), env)
}

// readAuthStatusFrom is readAuthStatus through the command argv.
func (d *Driver) readAuthStatusFrom(ctx context.Context, argv []string, env map[string]string) (signInStatus, int, error) {
	out, rc, err := d.runInContext(ctx, argv, env, statusTimeout)
	if err != nil {
		return signInStatus{}, rc, err
	}
	var status signInStatus
	if json.Unmarshal(out, &status) != nil {
		return signInStatus{}, rc, errors.New("tmux: auth status printed no JSON")
	}
	return status, rc, nil
}

// runProof runs the proof argv in the sessions' context. It passes on exit 0
// with non-empty stdout; the model's own words are never kept.
func (d *Driver) runProof(ctx context.Context, env map[string]string) *fleet.CredentialProof {
	at := d.now()
	out, rc, err := d.runInContext(ctx, d.proofArgv(), env, proofTimeout)
	if err != nil || rc != 0 || len(strings.TrimSpace(string(out))) == 0 {
		reason := "the proof session did not answer"
		if err != nil {
			reason = "the proof session could not be started"
		}
		return &fleet.CredentialProof{State: fleet.ProofFailed, Reason: reason, At: &at}
	}
	return &fleet.CredentialProof{State: fleet.ProofPassed, At: &at}
}

// startSignInSession starts the scratch session running the CLI's sign-in. An
// error leaves no session behind.
func (d *Driver) startSignInSession(ctx context.Context, att *signInAttempt, env map[string]string) error {
	clone := map[string]string{"BROWSER": "true"}
	for k, v := range env {
		if k == "BROWSER" {
			continue
		}
		clone[k] = v
	}
	envPath, err := d.stageEnv(clone)
	if err != nil {
		return &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: d.machine, Message: "the sign-in environment could not be staged"}
	}
	cwd := d.signInDir()
	command := d.signInArgv()
	if att.folder != "" {
		// The staged file is removed after envCaptureWindow, and a login shell
		// slower than that does not start the CLI (muster #836). An add's folder
		// goes on the command itself as well, so its sign-in cannot land in the
		// machine's own whatever the file held.
		command = append([]string{"/usr/bin/env", "BROWSER=true", configDirVar + "=" + att.folder}, command...)
	}
	// muster #836: the wrapper writes this just before it starts the CLI, so
	// watchSignIn can tell a CLI that exited 0 from a shell that ended 0 without
	// ever starting it.
	// A name of its own: a created session's record has a reader that removes
	// it, and that reader must never find this one.
	att.record = d.envRecordPath() + "-signin"
	argv := loginWrap(d.loginShell(), att.record, envPath, cwd, command)
	args := append([]string{"new-session", "-d", "-x", "1000", "-s", att.name, "-c", cwd, "--"}, argv...)
	args = append(args, ";", "set-option", "-t", att.name, "remain-on-exit", "on")
	// muster #828: the sign-in flow has no deadline of its own.
	startCtx, cancelStart := context.WithTimeout(ctx, d.deadline)
	defer cancelStart()
	if _, err := d.newSession(startCtx, att.name, args); err != nil {
		// The multiplexer may have made the session and still answered an
		// error, and the sweep of leftover sessions runs once per process
		// (muster #844). ctx may be what ended, so the kill gets its own.
		d.killSignInSession(context.Background(), att.name)
		removeEnvRecord(att.record)
		if envPath != "" {
			_ = os.Remove(envPath)
		}
		return &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: d.machine, Retryable: true,
			Message: "the sign-in session could not be started"}
	}
	if envPath != "" {
		go d.sweepStagedEnv(envPath)
	}
	if pane := d.paneOf(ctx, att.name); pane != "" {
		d.signIn().mu.Lock()
		att.pane = pane
		d.signIn().mu.Unlock()
	}
	return nil
}

// waitForURL polls the attempt's pane until the sign-in address appears or
// signInURLTimeout passes. It also stops as soon as the attempt has left
// pending: the watcher resolves an attempt whose CLI exits before printing an
// address, and waiting the full timeout to write "no address in time" over that
// outcome would be wrong (muster #617 rework 1, item 3).
func (d *Driver) waitForURL(ctx context.Context, att *signInAttempt) string {
	deadline := d.now().Add(signInURLTimeout)
	for {
		if url := signInURLRe.FindString(d.capturePane(ctx, att.name)); url != "" {
			return url
		}
		m := d.signIn()
		m.mu.Lock()
		left := att.settled || att.login.State != fleet.LoginPending
		m.mu.Unlock()
		if left {
			return ""
		}
		if !d.now().Before(deadline) {
			return ""
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// watchSignIn reads only whether the scratch session's pane is dead, then
// resolves the attempt: exit 0 proves, a non-zero exit fails, the deadline
// expires, a vanished session fails.
func (d *Driver) watchSignIn(att *signInAttempt) {
	ctx := context.Background()
	// The wrapper's record goes before the attempt is reported settled, and
	// only once: nothing done for this attempt afterwards can touch the next.
	dropRecord := sync.OnceFunc(func() { removeEnvRecord(att.record) })
	defer dropRecord()
	for {
		m := d.signIn()
		m.mu.Lock()
		settled := att.settled
		deadline := att.deadline
		m.mu.Unlock()
		if settled {
			return
		}
		if !d.now().Before(deadline) {
			d.resolveExpired(ctx, att)
			return
		}
		dead, status, statusRead, ok := d.paneDead(ctx, att.pane, att.name)
		switch {
		case !ok:
			// The session is gone: nothing to read from it any more.
			d.resolveFailed(ctx, att, "the sign-in session ended before the CLI reported a result")
			return
		case dead && !statusRead:
			// muster #850: the pane is dead but the multiplexer has not filled
			// its exit status, so nothing here can settle the attempt. Reading
			// that empty field as 0 would call a failed CLI a success, and on a
			// machine already signed in the checks that follow could answer
			// `approved` from the older sign-in. paneDead has already given the
			// server a child to collect and read again; leave the attempt
			// pending and let a later poll — or the deadline — settle it,
			// rather than guess.
		case dead:
			_, ran := os.Stat(att.record)
			dropRecord()
			if status == envRefusedStatus {
				d.resolveFailed(ctx, att, "the sign-in did not start: its login shell did not get the whole environment (it was gone, or a name is read-only); start again")
				return
			}
			if status != 0 {
				d.resolveFailed(ctx, att, "the CLI did not accept the sign-in; start again for a new address")
				return
			}
			if ran != nil {
				d.resolveFailed(ctx, att, "the sign-in did not start: the login shell ended without starting the CLI; start again")
				return
			}
			if att.folder != "" {
				d.resolveAdd(ctx, att)
				return
			}
			d.resolveApproved(ctx, att)
			return
		}
		time.Sleep(signInPollGap)
	}
}

// resolveApproved runs the status-then-proof pass for a sign-in the CLI
// reported done, and settles the attempt.
func (d *Driver) resolveApproved(ctx context.Context, att *signInAttempt) {
	d.killSignInSession(ctx, att.name)
	env, envErr := d.signInEnv()
	if envErr != nil {
		d.resolveFailed(ctx, att, "the session environment could not be prepared after the sign-in")
		return
	}
	status, _, err := d.readAuthStatus(ctx, env)
	switch {
	case err != nil:
		d.resolveFailed(ctx, att, "the runtime did not answer a status read after the sign-in")
		return
	case !status.LoggedIn:
		d.resolveFailed(ctx, att, "the sign-in did not store a credential")
		return
	case !status.isSubscription():
		d.resolveFailed(ctx, att, "the runtime reported a sign-in method other than a Claude subscription ("+status.method()+")")
		return
	}
	// pending/proving: the client polls while the proof runs.
	m := d.signIn()
	m.mu.Lock()
	att.login.State = fleet.LoginProving
	att.login.NeedsCode = false
	att.login.URL = ""
	m.mu.Unlock()

	out := d.proveStatus(ctx, status, env)
	m.mu.Lock()
	att.login = out
	att.login.ID = att.id
	att.settled = true
	// The settled attempt stays as m.attempt so the id-scoped GET keeps
	// answering with its terminal outcome — the client that submits the code
	// then polls learns `approved` this way. A new StartLogin replaces it (its
	// own reuse check requires a live attempt).
	m.hasCurrent = false
	m.attemptGen++
	m.mu.Unlock()
}

// endSignInSession kills an attempt's session and, for an add, removes what it
// signed in to. Both come before the outcome is visible, so a caller that reads
// a failed add finds nothing left of it.
func (d *Driver) endSignInSession(ctx context.Context, att *signInAttempt) {
	d.killSignInSession(ctx, att.name)
	if att.folder != "" {
		d.discardStaged(att.folder)
	}
}

// resolveFailed settles an attempt as failed with a fixed reason, killing the
// session.
func (d *Driver) resolveFailed(ctx context.Context, att *signInAttempt, reason string) {
	d.endSignInSession(ctx, att)
	m := d.signIn()
	m.mu.Lock()
	if !att.settled {
		att.settled = true
		att.login.State = fleet.LoginFailed
		att.login.Reason = reason
		att.login.NeedsCode = false
		att.login.URL = ""
		// The attempt stays in its slot so a poll by id learns `failed`. An add
		// changes nothing the machine's own sign-in reports.
		if att.folder == "" {
			m.hasCurrent = false
			m.attemptGen++
		}
	}
	m.mu.Unlock()
}

// resolveExpired settles an attempt the person never finished in time.
func (d *Driver) resolveExpired(ctx context.Context, att *signInAttempt) {
	d.endSignInSession(ctx, att)
	m := d.signIn()
	m.mu.Lock()
	if !att.settled {
		att.settled = true
		att.login.State = fleet.LoginExpired
		att.login.Reason = "nobody approved the sign-in in time; start again for a new address"
		att.login.NeedsCode = false
		att.login.URL = ""
		// The attempt stays in its slot so a poll by id learns `expired`.
		if att.folder == "" {
			m.hasCurrent = false
			m.attemptGen++
		}
	}
	m.mu.Unlock()
}

// --- the scratch session mechanics -----------------------------------------

// runInContext runs argv once in a throwaway session on the sessions' own
// context, returning its stdout and exit code. stdout and the exit code are
// written to a fresh 0700 directory, stderr is dropped and stdin is /dev/null.
// The session is killed on the way out, whether it failed to start, finished or
// the timeout fired.
func (d *Driver) runInContext(ctx context.Context, argv []string, env map[string]string, timeout time.Duration) ([]byte, int, error) {
	if err := d.guardServerStart(ctx); err != nil {
		return nil, 0, err
	}
	dir, err := os.MkdirTemp("", "muster-signin-")
	if err != nil {
		return nil, 0, err
	}
	defer os.RemoveAll(dir)
	outPath := filepath.Join(dir, "out")
	rcPath := filepath.Join(dir, "rc")

	envPath, err := d.stageEnv(env)
	if err != nil {
		return nil, 0, err
	}
	if envPath != "" {
		defer os.Remove(envPath)
	}

	// $1 and $2 are the output and exit-code paths; everything after them is
	// the caller's argv, run verbatim (nothing is spliced into the script).
	const capture = `out=$1; rc=$2; shift 2; "$@" </dev/null >"$out" 2>/dev/null; printf '%s' "$?" >"$rc"`
	inner := append([]string{"/bin/sh", "-c", capture, "muster-signin", outPath, rcPath}, argv...)
	wrapped := loginWrap(d.loginShell(), "", envPath, dir, inner)
	name := reservedSignInPrefix + d.nonce()
	args := append([]string{"new-session", "-d", "-x", "1000", "-s", name, "-c", dir, "--"}, wrapped...)
	args = append(args, ";", "set-option", "-t", name, "remain-on-exit", "on")
	// Registered before the start: a call that answers an error can still have
	// made the session (muster #844).
	defer d.killSignInSession(context.Background(), name)
	startCtx, cancelStart := context.WithTimeout(ctx, d.deadline) // muster #828
	defer cancelStart()
	if _, err := d.newSession(startCtx, name, args); err != nil {
		return nil, 0, err
	}

	deadline := d.now().Add(timeout)
	for {
		if rc, ok := readRC(rcPath); ok {
			out, _ := os.ReadFile(outPath)
			return out, rc, nil
		}
		// A single read, no retry: this loop only needs to know the pane is
		// gone, not its exit status, so it does not pay paneDead's child-poke
		// for an empty status (muster #850).
		if dead, _, _, live := d.readPaneDead(ctx, name); !live || dead {
			// The program can finish between the read above and this liveness
			// check — it writes the exit code and then exits, and the pane is
			// only marked dead after that — so read the exit code once more
			// before calling the run a failure. Without this, a run that
			// plainly succeeded is reported as "ended without a result"
			// (muster #617 rework 1, item 1).
			if rc, ok := readRC(rcPath); ok {
				out, _ := os.ReadFile(outPath)
				return out, rc, nil
			}
			// A pane the multiplexer cannot resolve at all is a session that
			// is already gone: stop now rather than wait out the timeout for a
			// result nothing can write any more (rework 1, item 2).
			return nil, 0, errors.New("tmux: the context session ended without a result")
		}
		if !d.now().Before(deadline) {
			return nil, 0, errors.New("tmux: the context session did not answer in time")
		}
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// readRC reads the exit code the capture script wrote, if it is there yet.
func readRC(path string) (int, bool) {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return 0, false
	}
	n := 0
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

// paneDead reports whether the pane is dead and, if so, the process's exit
// status. ok is false when the target does not resolve: the session is gone.
// status and statusRead are meaningful only when dead and ok are true:
// statusRead is false when the multiplexer has not yet filled the exit status,
// which is NOT the same fact as an exit status of 0 (muster #850).
//
// A target that is not there is answered with EMPTY fields and exit 0 — not an
// error — so the emptiness is what says the session is gone. Reading only the
// "1" would call a vanished session alive for as long as any other session
// exists on the server (muster #617 rework 1, item 2). A live pane prints 0.
//
// # Why an empty exit status is not read as 0 (muster #850)
//
// A pane marked dead can carry an EMPTY `pane_dead_status` for a while: the
// multiplexer fills it only when it collects the pane's child, and it has been
// measured to leave it empty until ANOTHER child of its server ends (about one
// pane in a hundred that ends within milliseconds). Defaulting that empty field
// to 0 read a sign-in CLI that FAILED as one that succeeded, which on an
// already-signed-in machine can answer `approved`. So when the field is empty
// this gives the server such a child and reads again; if the status is still not
// there it is reported as unread (statusRead false), never as 0.
func (d *Driver) paneDead(ctx context.Context, pane, name string) (dead bool, status int, statusRead bool, ok bool) {
	target := pane
	if target == "" {
		target = name
	}
	if target == "" {
		return false, 0, false, false
	}
	dead, status, statusRead, ok = d.readPaneDead(ctx, target)
	if !ok || !dead || statusRead {
		return
	}
	// Give the server a child to collect (a backgrounded, silent, exit-0 job —
	// the shape probeServerContext uses; a foreground `run-shell` whose client
	// dies can crash the server and every session on it, muster #389), then
	// read the status again a bounded number of times.
	d.pokeServerForChild()
	for i := 0; i < paneStatusPokeTries; i++ {
		time.Sleep(paneStatusPokeGap)
		dead, status, statusRead, ok = d.readPaneDead(ctx, target)
		if !ok || !dead || statusRead {
			return
		}
	}
	return
}

// readPaneDead is one read of a pane's dead flag and exit status, with no
// retry. See paneDead for what statusRead means.
func (d *Driver) readPaneDead(ctx context.Context, target string) (dead bool, status int, statusRead bool, ok bool) {
	out, err := d.run(ctx, d.bin, "display-message", "-p", "-t", target, paneDeadFormat)
	if err != nil {
		return false, 0, false, false
	}
	fields := strings.SplitN(strings.TrimSpace(string(out)), "\t", 2)
	if len(fields) == 0 || strings.TrimSpace(fields[0]) == "" {
		return false, 0, false, false
	}
	if fields[0] != "1" {
		return false, 0, false, true
	}
	if len(fields) == 2 {
		if n, err := readInt(fields[1]); err == nil {
			return true, n, true, true
		}
	}
	// Dead, but the exit status is not (yet) readable: not 0.
	return true, 0, false, true
}

const (
	// paneStatusPokeTries is how many times paneDead re-reads a dead pane's
	// exit status after giving the multiplexer a child to collect.
	paneStatusPokeTries = 4
)

// paneStatusPokeGap is how long paneDead waits between reads of an unread exit
// status. A variable so a test can shorten it.
var paneStatusPokeGap = 50 * time.Millisecond

// paneStatusPokeTimeout bounds the poked `run-shell -b` client. The job itself
// is backgrounded so the client returns at once; this is only a guard against a
// client that cannot reach the server at all, and is deliberately generous so a
// healthy poke always gets through.
const paneStatusPokeTimeout = 2 * time.Second

// pokeServerForChild runs one backgrounded, silent, exit-0 job on the
// multiplexer's server, so that it collects a child and fills the exit status
// of a pane it has left empty (muster #850). It is never a foreground
// `run-shell`: the server prints a foreground job's output to the client that
// asked, and killing that client when the job outlives it once crashed the
// server and every session on it (muster #389). Backgrounded, silent and
// exit-0 there is nothing to print. Best effort: nothing here depends on the
// job's own result.
func (d *Driver) pokeServerForChild() {
	ctx, cancel := context.WithTimeout(context.Background(), paneStatusPokeTimeout)
	defer cancel()
	script := "/bin/sh -c 'exit 0' >/dev/null 2>&1; exit 0"
	_, _ = d.run(ctx, d.bin, "run-shell", "-b", script)
}

// readInt parses a small non-negative integer.
func readInt(s string) (int, error) {
	if s == "" {
		return 0, errors.New("tmux: empty number")
	}
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("tmux: not a number")
		}
		n = n*10 + int(s[i]-'0')
	}
	return n, nil
}

// paneOf reads the pane id of a freshly started session's only pane.
func (d *Driver) paneOf(ctx context.Context, name string) string {
	out, err := d.run(ctx, d.bin, "list-panes", "-t", name, "-F", "#{pane_id}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
}

// capturePane reads a session's visible screen, joined so a wrapped address
// comes back on one line.
func (d *Driver) capturePane(ctx context.Context, name string) string {
	out, err := d.run(ctx, d.bin, "capture-pane", "-p", "-J", "-t", name)
	if err != nil {
		return ""
	}
	return string(out)
}

// killSignInSession removes a scratch session, best effort.
func (d *Driver) killSignInSession(ctx context.Context, name string) {
	if name == "" {
		return
	}
	// muster #828: its callers have no deadline of their own.
	ctx, cancel := context.WithTimeout(ctx, d.deadline)
	defer cancel()
	_, _ = d.run(ctx, d.bin, "kill-session", "-t", exactSession(name))
}

// sweepSignInSessions kills any reserved-prefix session a previous instance
// left behind, once per process. Their state is gone with the previous
// manager, so nothing can finish them.
func (d *Driver) sweepSignInSessions(ctx context.Context, m *signInManager) {
	m.sweepMu.Lock()
	defer m.sweepMu.Unlock()
	if m.swept {
		return
	}
	m.swept = true
	out, err := d.run(ctx, d.bin, "list-sessions", "-F", "#{session_name}")
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(out), "\n") {
		name := strings.TrimSpace(line)
		if strings.HasPrefix(name, reservedSignInPrefix) {
			d.killSignInSession(ctx, name)
		}
	}
}

// deleteBufferTimeout bounds dropping the sign-in code's paste buffer after a
// failed paste.
const deleteBufferTimeout = 2 * time.Second

// deliverCode writes the code to a 0600 file, pastes it unbracketed into the
// pane through the multiplexer buffer, presses Enter, and drops the buffer and
// the file. The code is never an argv and never kept.
func (d *Driver) deliverCode(ctx context.Context, pane string, code []byte) error {
	dir := d.signInDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "code-")
	if err != nil {
		return err
	}
	path := f.Name()
	if _, err := f.Write(code); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return err
	}
	defer os.Remove(path)

	nonce := "muster-signin-" + d.nonce()
	// load-buffer then paste, unbracketed (no -p): the CLI's prompt does not
	// enable bracketed paste, so the plain form is what it reads.
	if _, err := d.run(ctx, d.bin, "load-buffer", "-b", nonce, path, ";",
		"paste-buffer", "-d", "-b", nonce, "-t", pane); err != nil {
		// The paste may not have run; drop the buffer explicitly.
		// Its own time: ctx may be what ended, and the buffer holds the code.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteBufferTimeout)
		defer cancel()
		_, _ = d.run(dctx, d.bin, "delete-buffer", "-b", nonce)
		return err
	}
	if _, err := d.run(ctx, d.bin, "send-keys", "-t", pane, "C-m"); err != nil {
		return err
	}
	return nil
}

// signInDir is where the code file is staged: the state directory's signin/
// folder when there is one, else the system temp directory.
func (d *Driver) signInDir() string {
	if d.store != nil {
		if sub := filepath.Join(d.store.Dir(), "signin"); os.MkdirAll(sub, 0o700) == nil {
			return sub
		}
	}
	return os.TempDir()
}

// --- validation and small helpers ------------------------------------------

// tokenVars are the variables that hand the runtime a key or a token.
var tokenVars = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"}

// shadowingEnv names the first environment variable that would shadow a
// subscription sign-in, if the environment carries one.
func shadowingEnv(env map[string]string) (string, bool) {
	for _, name := range tokenVars {
		if _, ok := env[name]; ok {
			return name, true
		}
	}
	return "", false
}

// validateSignInCode refuses a code the CLI would not accept whole: 1 to 1024
// printable non-space ASCII bytes, with at least one "#" and text on both
// sides of the first. A code with no "#" is refused rather than pasted, so the
// attempt stays pending and a person can copy all of it.
func validateSignInCode(code []byte) error {
	bad := func(msg string) error {
		return &fleet.Error{Kind: fleet.ErrorInvalid, Message: msg}
	}
	if len(code) == 0 || len(code) > maxSignInCode {
		return bad("the sign-in code must be 1 to " + fmt.Sprint(maxSignInCode) + " characters")
	}
	hash := -1
	for i, c := range code {
		if c < 0x21 || c > 0x7e {
			return bad("the sign-in code must be printable ASCII with no spaces")
		}
		if c == '#' && hash < 0 {
			hash = i
		}
	}
	if hash <= 0 || hash == len(code)-1 {
		return bad("copy all of the code, including the # in the middle")
	}
	return nil
}

// zeroBytes overwrites b.
func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// timestampPtr wraps a time for a wire field.
func timestampPtr(t time.Time) *fleet.Timestamp {
	out := fleet.Timestamp(t)
	return &out
}
