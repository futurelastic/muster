package tmux

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/accountfolder"
	"github.com/futurelastic/muster/internal/driver"
)

// Putting a session on an account, and keeping it there (muster #795).
//
// A create is bound to an account when it names one, or when it names none and a
// default account was chosen. A bound session runs on that account and nothing
// else: the machine's declared sessionEnv hands it no token and no
// configuration folder, and a token the login shell or the service's own
// environment would pass down is removed on its command line. Nothing starts on
// another account in place of one that cannot be used; the create is refused.
//
// A create that names no account, on a machine where no default was chosen, is
// started as it always was.

// accountBinding is the account a create binds its session to. The zero value
// binds it to none.
type accountBinding struct {
	id string
	// folder is the account folder, "" for the machine's own sign-in.
	folder string
}

// bindAccount decides which account the session spec asks for is bound to,
// refusing a create that cannot be honoured. It changes nothing and reads only
// files.
func (d *Driver) bindAccount(spec fleet.SessionSpec) (accountBinding, error) {
	var none accountBinding
	if spec.Account == "" && (spec.KeepUnboundAccount || !d.buildsClaudeArgv) {
		return none, nil
	}
	if !d.buildsClaudeArgv {
		return none, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
			Message: "create: this driver does not run the agent CLI itself, so it cannot put a session on a named account"}
	}
	token, configDir := callerCredential(spec)
	want := spec.Account
	if want == "" {
		// What the create hands the session itself is the caller's own choice of
		// credential, which the default does not override.
		if token || configDir != "" {
			return none, nil
		}
		st, err := d.accountsRecord()
		if err != nil {
			return none, err
		}
		chosen, noDefault := st.startDefault()
		if noDefault {
			return none, &fleet.Error{Kind: fleet.ErrorConflict, Reason: fleet.ReasonDefaultAccountGone, Machine: d.machine,
				Message: "create: this machine has no default account; name an account, or choose a default"}
		}
		if chosen == "" {
			return none, nil
		}
		want = chosen
	}
	held, err := d.heldAccounts()
	if err != nil {
		return none, err
	}
	for _, a := range held {
		if a.id != want {
			continue
		}
		// Naming an account and also handing a credential asks for two. The one
		// exception is naming that account's own folder, which asks for one.
		if token || (configDir != "" && !d.sameAccountFolder(configDir, a.folder)) {
			return none, &fleet.Error{Kind: fleet.ErrorInvalid, Machine: d.machine,
				Message: "create: a create that names an account cannot also hand the session a token or another " +
					"configuration folder; remove one of the two"}
		}
		return accountBinding{id: a.id, folder: a.folder}, nil
	}
	if spec.Account == "" {
		return none, &fleet.Error{Kind: fleet.ErrorConflict, Reason: fleet.ReasonDefaultAccountGone, Machine: d.machine,
			Message: "create: the account chosen as this machine's default is no longer held, and no other account is used " +
				"in its place; name an account, or choose a new default"}
	}
	return none, &fleet.Error{Kind: fleet.ErrorInvalid, Reason: fleet.ReasonAccountUnknown, Machine: d.machine,
		Message: "create: this machine holds no account with that id; see the account list"}
}

// CheckAccount implements driver.AccountChecker.
func (d *Driver) CheckAccount(spec fleet.SessionSpec) error {
	_, err := d.bindAccount(spec)
	return err
}

func (d *Driver) sameAccountFolder(dir, folder string) bool {
	if folder == "" {
		return false
	}
	path, ok, err := d.accounts.Folder(dir)
	return err == nil && ok && path == folder
}

// callerCredential is what a create itself hands its session to run on: whether
// it hands a token, and the configuration folder it names.
func callerCredential(spec fleet.SessionSpec) (token bool, configDir string) {
	var settings struct {
		Env          map[string]any `json:"env"`
		APIKeyHelper any            `json:"apiKeyHelper"`
	}
	// Settings that do not decode are refused further on.
	_ = json.Unmarshal(spec.Settings, &settings)
	token = settings.APIKeyHelper != nil
	for _, name := range credentialVars {
		fromSettings, _ := settings.Env[name].(string)
		for _, v := range []string{spec.Env[name], fromSettings} {
			switch {
			case v == "":
			case name != configDirVar:
				token = true
			case configDir == "":
				configDir = v
			case configDir != v:
				// Two folders are no one account's.
				token = true
			}
		}
	}
	return token, configDir
}

// accountCommand is the command a bound session's agent is started through: env,
// taking out every token the pane would otherwise inherit. For the machine's own
// sign-in it also takes out an inherited configuration folder, or sets the
// machine's default one where that is not the runtime's conventional folder.
func (d *Driver) accountCommand(b accountBinding) []string {
	argv := []string{"env"}
	for _, name := range credentialVars {
		if name != configDirVar {
			argv = append(argv, "-u", name)
		}
	}
	assign := ""
	if b.id == primaryAccountID {
		home, _ := os.UserHomeDir()
		if dir := ownSignInConfigDir(d.accounts.ConfigDir(), home); dir == "" {
			argv = append(argv, "-u", configDirVar)
		} else {
			assign = configDirVar + "=" + dir
		}
	}
	argv = append(argv, "--")
	if assign != "" {
		argv = append(argv, assign)
	}
	return argv
}

// ownSignInConfigDir is what the configuration folder variable must hold for a
// run on the machine's own sign-in, by a runtime whose home folder is home: ""
// when it must not be set, which is where the default folder cfg is the
// runtime's conventional one.
func ownSignInConfigDir(cfg, home string) string {
	if cfg == "" || (home != "" && cfg == filepath.Join(home, ".claude")) {
		return ""
	}
	return cfg
}

// runningAccount names the account of a session started on the account folder
// account (primaryAccountID for the machine's own sign-in) with the credential
// credential, and that account's digest. Both are "" when there is no such
// record, or when the session was handed something else to run on as well: it
// is then not known to be running on the account.
func (d *Driver) runningAccount(account, credential string) (id, digest string) {
	switch account {
	case "":
		return "", ""
	case primaryAccountID:
		digest = credentialDefault
	default:
		digest = credentialIdentity(map[string]string{configDirVar: filepath.Join(d.accounts.Root(), account)})
	}
	if credential != digest {
		return "", ""
	}
	return account, digest
}

// accountContinuePrefix opens the one option the service answers by itself, in
// lower case with a plain apostrophe.
const accountContinuePrefix = "continue, and don't ask again for "

// accountChangeAddresses reads the two accounts out of that option's label,
// "Continue, and don't ask again for <was> → <now>". Each is the first word on
// its side, and each must be an address.
func accountChangeAddresses(label string) (was, now string, ok bool) {
	left, right, found := strings.Cut(label, "→")
	at := len(accountContinuePrefix)
	// The prefix is matched in the folded label; the apostrophe is the one
	// character whose two forms differ in length.
	left = strings.ReplaceAll(strings.TrimSpace(left), "’", "'")
	if !found || len(left) < at || !strings.EqualFold(left[:at], accountContinuePrefix) {
		return "", "", false
	}
	first := func(s string) string {
		f := strings.Fields(s)
		if len(f) == 0 || !strings.Contains(f[0], "@") {
			return ""
		}
		return f[0]
	}
	was, now = first(left[at:]), first(right)
	return was, now, was != "" && now != ""
}

// sessionAccount is the held account the session of row r runs on, when that is
// known. A session this driver did not start names none, so it is taken to run
// on the one held account signed in as signedIn.
func (d *Driver) sessionAccount(r paneRow, held []heldAccount, address map[string]string, signedIn string) (string, bool) {
	credential := rowCredential(r)
	match := func(want func(heldAccount) bool) (string, bool) {
		found, n := "", 0
		for _, a := range held {
			if want(a) {
				found, n = a.id, n+1
			}
		}
		return found, n == 1
	}
	switch {
	case r.account != "":
		id, _ := d.runningAccount(r.account, credential)
		return match(func(a heldAccount) bool { return a.id == id })
	case r.managed:
		// A token names no held account.
		return match(func(a heldAccount) bool { return a.digest == credential })
	default:
		return match(func(a heldAccount) bool { return strings.EqualFold(address[a.id], signedIn) })
	}
}

// accountChangeAllowed says whether the service may continue past the
// account-changed dialog of row r by itself, given the label of the option it
// would choose; "" when it may (muster #735).
//
// It may in one case: the sign-in of the folder the session runs on was replaced
// by another account's. Continuing never carries a conversation between two
// accounts this machine holds (muster #789, #795), and what cannot be read is
// not taken to be fine.
func (d *Driver) accountChangeAllowed(r paneRow, label string) driver.AccountChangeReason {
	was, now, ok := accountChangeAddresses(label)
	if !ok {
		return driver.AccountChangeUnknownAccount
	}
	held, err := d.heldAccounts()
	if err != nil {
		return driver.AccountChangeUnknownAccount
	}
	address := make(map[string]string, len(held))
	state := make(map[string]fleet.AccountState, len(held))
	for _, a := range held {
		stateFile, follow, configDir := d.credentialPath, true, d.accounts.ConfigDir()
		if a.folder != "" {
			stateFile, follow, configDir = accountfolder.StateFileIn(a.folder), false, a.folder
		}
		account, st, _ := d.storedSignIn(stateFile, follow, configDir)
		// An account nobody is signed in to holds no address. One that could not
		// be read might hold either of the dialog's.
		if st == fleet.AccountUnknown {
			return driver.AccountChangeUnknownAccount
		}
		address[a.id], state[a.id] = account.Email, st
	}
	id, ok := d.sessionAccount(r, held, address, now)
	if !ok || state[id] != fleet.AccountOK {
		return driver.AccountChangeUnknownAccount
	}
	if !strings.EqualFold(address[id], now) {
		return driver.AccountChangeOtherAccount
	}
	for _, a := range held {
		if a.id != id && strings.EqualFold(address[a.id], was) {
			return driver.AccountChangeOtherAccount
		}
	}
	return ""
}

var _ driver.AccountChecker = (*Driver)(nil)
