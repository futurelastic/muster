package tmux

import (
	"encoding/json"
	"os"
	"path/filepath"

	fleet "github.com/futurelastic/muster"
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
		chosen, err := d.chosenDefault()
		if err != nil || chosen == "" {
			return none, err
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
		cfg := d.accounts.ConfigDir()
		home, err := os.UserHomeDir()
		if cfg == "" || (err == nil && cfg == filepath.Join(home, ".claude")) {
			argv = append(argv, "-u", configDirVar)
		} else {
			assign = configDirVar + "=" + cfg
		}
	}
	argv = append(argv, "--")
	if assign != "" {
		argv = append(argv, assign)
	}
	return argv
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

var _ driver.AccountChecker = (*Driver)(nil)
