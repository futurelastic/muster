package codex

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/futurelastic/muster/internal/keeper"
)

// The modes of what stands between the service and its sessions (ADR 901 § 8). The
// sandbox keeps a session's tools from reading and writing here, and not from changing
// a mode: a tool can close a folder of this service to the service itself. So the
// modes are put back before each use.

// modesRepaired is how long the end of a session goes on repairing against a tool that
// keeps closing a folder, once its server was killed.
const modesRepaired = 10 * time.Second

// repairEvery is how often the modes are put back while a step of an end runs.
const repairEvery = 50 * time.Millisecond

// repairModes gives this driver's folders and files their modes back, and those of the
// named sessions, parents first. It creates nothing and reports nothing: what still
// cannot be used fails at its use, with its own reason.
//
// A session cannot put a link or another file here, because it cannot write here. A
// link is still never followed, and nothing of another user is touched.
func repairModes(stateDir string, keys ...string) {
	own := filepath.Join(stateDir, folderName)
	if fi, err := os.Lstat(stateDir); err == nil && fi.IsDir() && ownedByUs(fi) && fi.Mode().Perm()&0o700 != 0o700 {
		// Its other bits are not this driver's to say.
		_ = os.Chmod(stateDir, fi.Mode().Perm()|0o700)
	}
	for _, dir := range []string{own, filepath.Join(own, sessionsName), filepath.Join(own, seatsName), filepath.Dir(keeper.SocketPath(stateDir, own))} {
		setMode(dir, 0o700)
	}
	setMode(filepath.Join(own, registerName+".json"), 0o600)
	for _, key := range keys {
		dir := filepath.Join(own, sessionsName, key)
		held := filepath.Join(dir, keeperName)
		setMode(dir+".json", 0o600)
		// The guard's copy beside the keeper's folder keeps the modes it was made with.
		setMode(dir, 0o700)
		for _, folder := range []string{held, filepath.Join(held, "journal")} {
			setMode(folder, 0o700)
			entries, _ := os.ReadDir(folder)
			for _, e := range entries {
				if !e.IsDir() {
					setMode(filepath.Join(folder, e.Name()), 0o600)
				}
			}
		}
		setMode(keeper.SocketPath(stateDir, held), 0o600)
	}
}

// repairAllModes is repairModes for every session there is a record of.
func repairAllModes(stateDir string) {
	repairModes(stateDir) // or the list of them could not be read
	entries, _ := os.ReadDir(filepath.Join(stateDir, folderName, sessionsName))
	var keys []string
	for _, e := range entries {
		if key := strings.TrimSuffix(e.Name(), ".json"); isSeatID(key) {
			keys = append(keys, key)
		}
	}
	repairModes(stateDir, keys...)
}

func setMode(path string, want fs.FileMode) {
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&fs.ModeSymlink != 0 || !ownedByUs(fi) || fi.Mode().Perm() == want {
		return
	}
	_ = os.Chmod(path, want)
}

// ender takes the steps that end one session, each after a repair of its modes.
//
// A tool that closes a folder again and again beats every repair while it runs, and
// what stops the tool is the end of its session. So when a step may still not be taken
// after the repair, the server is killed by the process id this service holds; its
// keeper then ends everything the server started, the tool with it, and the step is
// tried until it works. The repair goes on while a step runs (repairingDuring).
type ender struct {
	d      *Driver
	key    string
	server *keeper.AgentInfo
	label  string // the session's, on macOS
	// stopped, nil for nothing, is called when its keeper has ended and its folder is still
	// there. It can be called again by a later try.
	stopped func()
	// until is when it gives up; zero while the server was not killed for it.
	until time.Time
}

func (e *ender) try(step func() error) error {
	for {
		repairModes(e.d.stateDir, e.key)
		err := e.repairingDuring(step)
		if err == nil || !errors.Is(err, fs.ErrPermission) || e.server == nil {
			return err
		}
		if !e.killed() {
			e.until = time.Now().Add(modesRepaired)
			e.d.logf("codex: a session's folders were closed from inside it, so its server is stopped at once")
			killServer(*e.server, e.label)
		} else if !time.Now().Before(e.until) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// repairingDuring runs step and puts the modes back again and again under it. A step
// waits for the keeper, and the keeper writes how its run ended into its own folder, which
// the tool may have closed once more after the last repair and before the keeper ended it.
// Without a repair in that wait the keeper gives the record up and the seat is kept back
// (muster #930).
func (e *ender) repairingDuring(step func() error) error {
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(repairEvery)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				repairModes(e.d.stateDir, e.key)
			}
		}
	}()
	// No repair goes on once the step is over.
	defer func() { close(done); <-stopped }()
	return step()
}

func (e *ender) killed() bool { return !e.until.IsZero() }
