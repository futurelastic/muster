package tmux

import (
	"errors"
	"log"
	"path/filepath"
	"slices"
	"strings"

	"github.com/futurelastic/muster/internal/accountfolder"
	"github.com/futurelastic/muster/internal/state"
)

// The default account for a program the service does not start (muster #985):
// what environment such a program runs with. It reads the state directory and
// the account folders and writes nothing, so it works while the service is
// stopped and beside one that is running. It decides by the same rules as a
// create that names no account (accountbind.go).

// accountLayoutDocument is the state document holding where the accounts are.
// A reader outside the service cannot work that out: the default folder follows
// variables of the service's own environment.
const accountLayoutDocument = "account-layout"

// accountLayout is where the service keeps its accounts. Empty, it says the
// service keeps none.
type accountLayout struct {
	Root        string `json:"root,omitempty"`
	ConfigDir   string `json:"configDir,omitempty"`
	ProjectsDir string `json:"projectsDir,omitempty"`
	SessionsDir string `json:"sessionsDir,omitempty"`
}

// recordAccountLayout writes where this driver keeps accounts, once every option
// is in effect. A driver given no account folders was not asked to keep any, and
// records nothing.
func (d *Driver) recordAccountLayout() {
	if d.accountsCfg == nil || d.store == nil {
		return
	}
	var l accountLayout
	if d.accounts != nil {
		l = accountLayout{
			Root:        absolutePath(d.accounts.Root()),
			ConfigDir:   absolutePath(d.accounts.ConfigDir()),
			ProjectsDir: absolutePath(filepath.Clean(d.conversations.root)),
			SessionsDir: absolutePath(d.processSessionsRoot),
		}
	}
	if err := d.store.Save(accountLayoutDocument, l); err != nil {
		log.Printf("tmux: accounts: it could not be recorded where the accounts are, so a command started " +
			"outside the service on the default account is not told")
	}
}

// absolutePath is path as seen from any working folder; "" stays "".
func absolutePath(path string) string {
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return abs
}

// Why DefaultAccountEnviron refuses. No sentence names an account, a folder or an
// address.
var (
	errRunNoLayout = errors.New("no muster service that keeps accounts has used this state directory; " +
		"check --state-dir, or start the service once with this version")
	errRunUnreadable  = errors.New("the record of the accounts could not be read")
	errRunNoDefault   = errors.New("this machine has no default account; choose a default")
	errRunDefaultGone = errors.New("the account chosen as this machine's default is no longer held; choose a new default")
	errRunNotPrepared = errors.New("the default account's folder is not ready; start one session on it through the service first")
	errRunNoStateDir  = errors.New("no state directory was named")
)

// DefaultAccountEnviron is environ, the environment of a program about to be
// started outside the service, put on this machine's default account as the
// state directory stateDir records it now. The variables a bound session is
// denied are taken out, and the configuration folder is set where the account
// needs it. An error means nothing may be started.
func DefaultAccountEnviron(stateDir string, environ []string) ([]string, error) {
	if stateDir == "" {
		return nil, errRunNoStateDir
	}
	var l accountLayout
	found, err := state.Read(stateDir, accountLayoutDocument, &l)
	if err != nil {
		return nil, errRunUnreadable
	}
	if !found {
		return nil, errRunNoLayout
	}
	folders := accountfolder.New(accountfolder.Options{
		Root: l.Root, ConfigDir: l.ConfigDir, ProjectsDir: l.ProjectsDir, SessionsDir: l.SessionsDir,
	})
	if folders == nil {
		return nil, errRunNoLayout
	}
	var st accountsState
	if _, err := state.Read(stateDir, accountsDocument, &st); err != nil {
		return nil, errRunUnreadable
	}
	chosen, none := st.startDefault()
	if none {
		return nil, errRunNoDefault
	}
	// No default chosen is the machine's own sign-in.
	account := heldAccount{id: primaryAccountID}
	if chosen != "" {
		existing, err := folders.Existing()
		if err != nil {
			return nil, errRunUnreadable
		}
		gone, _ := ownSignInState(st, l.ConfigDir)
		held := heldFrom(existing, gone)
		i := slices.IndexFunc(held, func(a heldAccount) bool { return a.id == chosen })
		if i < 0 {
			return nil, errRunDefaultGone
		}
		account = held[i]
	}
	if account.folder != "" && !folders.Shares(account.folder) {
		return nil, errRunNotPrepared
	}

	out := make([]string, 0, len(environ)+1)
	home := ""
	for _, entry := range environ {
		name, value, _ := strings.Cut(entry, "=")
		if slices.Contains(credentialVars, name) {
			continue
		}
		// The first of two is the one a program reads.
		if name == "HOME" && home == "" {
			home = value
		}
		out = append(out, entry)
	}
	dir := account.folder
	if dir == "" {
		dir = ownSignInConfigDir(l.ConfigDir, home)
	}
	if dir != "" {
		out = append(out, configDirVar+"="+dir)
	}
	return out, nil
}
