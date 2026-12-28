package tmux

import (
	"log"
	"path/filepath"
	"runtime"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/accountfolder"
	"github.com/futurelastic/muster/internal/logtext"
)

// Account folders (muster #790): one configuration folder per account, owned by
// this driver. A create whose environment points the runtime at one gets it
// prepared and confined to it; choosing an account in a create is a separate
// matter. See internal/accountfolder for what the folder holds and why.
//
// # Why nothing about a running session changes
//
// The folder's transcript and per-process record entries are links to the ones
// the service already reads, so turns, state and the record of a session on any
// account are found by the same code, with no per-session mapping to keep.

// configDirVar is the variable that points the runtime at a configuration
// folder.
const configDirVar = "CLAUDE_CONFIG_DIR"

// accountsDirName is the folder under the state directory that holds them.
const accountsDirName = "accounts"

// AccountFolderOptions configure the account folders. The zero value is usable
// once the driver has a state store and a record root.
type AccountFolderOptions struct {
	// Root holds one folder per account. Default: <state directory>/accounts.
	Root string
	// ConfigDir is the default configuration folder. Default: the parent of the
	// record root (WithRecordRoot), when that is named "projects".
	ConfigDir string
	// StateFile is the default folder's state file. Default: beside ConfigDir
	// when that is the conventional dot-directory, inside it otherwise.
	StateFile string
}

// WithAccountFolders lets this driver prepare and keep account folders.
//
// Off by default, like the record root and the sandbox: a driver built for a
// test or by another program must not make links into a real user's
// configuration because a constructor was called.
func WithAccountFolders(o AccountFolderOptions) Option {
	return func(d *Driver) {
		c := o
		d.accountsCfg = &c
	}
}

// stateFileFor is where the runtime keeps the state file of configuration
// folder cfg: beside it for the conventional dot-directory, inside it for any
// other.
func stateFileFor(cfg string) string {
	if filepath.Base(cfg) == ".claude" {
		return filepath.Join(filepath.Dir(cfg), ".claude.json")
	}
	return filepath.Join(cfg, ".claude.json")
}

// installAccountFolders builds the folders once every option is in effect.
func (d *Driver) installAccountFolders() {
	if d.accountsCfg == nil || d.conversations == nil {
		return
	}
	o := *d.accountsCfg
	if o.Root == "" && d.store != nil && d.store.Dir() != "" {
		o.Root = filepath.Join(d.store.Dir(), accountsDirName)
	}
	projects := filepath.Clean(d.conversations.root)
	if o.ConfigDir == "" && filepath.Base(projects) == agentProjectsDir {
		o.ConfigDir = filepath.Dir(projects)
	}
	if o.ConfigDir == "" {
		return
	}
	if o.StateFile == "" {
		o.StateFile = stateFileFor(o.ConfigDir)
	}
	// On Linux the runtime keeps its sign-in in a file in the configuration
	// folder, so a missing file means signed out (muster #792). Elsewhere it may
	// be in the system's own store, and a missing file says nothing.
	d.signInInFile = runtime.GOOS == "linux"
	d.accounts = accountfolder.New(accountfolder.Options{
		Root:        o.Root,
		ConfigDir:   o.ConfigDir,
		StateFile:   o.StateFile,
		ProjectsDir: projects,
		SessionsDir: d.processSessionsRoot,
	})
}

// accountFolder is the account folder a session started with env runs on, or ""
// for any other configuration folder, including the default one.
func (d *Driver) accountFolder(env map[string]string) (string, error) {
	path, ok, err := d.accounts.Folder(env[configDirVar])
	if err != nil {
		return "", &fleet.Error{Kind: fleet.ErrorInvalid, Message: "create: " + configDirVar + ": " + err.Error(), Machine: d.machine}
	}
	if !ok {
		return "", nil
	}
	return path, nil
}

// prepareAccountFolder makes the folder ready before a session starts on it.
func (d *Driver) prepareAccountFolder(path string) error {
	rep, err := d.accounts.Prepare(path)
	if err != nil {
		return &fleet.Error{Kind: fleet.ErrorInvalid, Message: "create: preparing the account folder: " + err.Error(), Machine: d.machine}
	}
	if len(rep.Unshared) > 0 {
		log.Printf("tmux: account folder %s holds its own %v, so those are not shared with the default folder",
			logtext.Text(filepath.Base(path), logErrorMax), rep.Unshared)
	}
	return nil
}

// SyncAccountAnswers copies the one-time answers between the default state file
// and every account folder's (muster #790). Meant to be called on an interval;
// Create calls it too, so a session starts with the answers given so far. With
// no account folder it does nothing.
func (d *Driver) SyncAccountAnswers() (accountfolder.SyncResult, error) {
	return d.accounts.Sync()
}

// startSyncAttempts is how many passes a start makes before it gives up on a
// write, and startSyncPause how long it waits before the second.
const (
	startSyncAttempts = 3
	startSyncPause    = 50 * time.Millisecond
)

// carryAnswersForStart is sync for a session about to start. The interval pass
// makes good a write that was abandoned; a start cannot wait for it, so the pass
// is run again (muster #981). The result is the last pass's.
func carryAnswersForStart(sync func() (accountfolder.SyncResult, error), pause time.Duration) (res accountfolder.SyncResult, err error) {
	for attempt := 1; ; attempt++ {
		res, err = sync()
		if res.LostRace == 0 || attempt == startSyncAttempts {
			return res, err
		}
		time.Sleep(time.Duration(attempt) * pause)
	}
}
