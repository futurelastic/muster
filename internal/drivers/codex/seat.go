package codex

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/futurelastic/muster/internal/privfs"
)

// A seat is a folder of its own (ADR 901 § 1): the HOME, CODEX_HOME and TMPDIR of
// one server, with one sign-in in it.
const (
	homeName  = "home"
	codexName = "codex"
	tmpName   = "tmp"
	// signInName is where the runtime keeps the sign-in, inside CODEX_HOME.
	signInName = "auth.json"
	// settingsName is the runtime's settings file, inside CODEX_HOME.
	settingsName = "config.toml"
)

// seatSettings is what every server is started with, whatever it is for: the
// sign-in in a file and never in the system's keychain, no update of itself, and no
// tool that runs on the provider's side, where no guard here can refuse it. Without
// `apps = false` the server connects to the provider's tool server, and without
// `plugins = false` it syncs plugins into the home (both measured on 0.180.0).
//
// `shell_snapshot = false` stops the server writing a snapshot of the session's shell
// environment, credentials and every other `sessionEnv` value included, to
// `CODEX_HOME/shell_snapshots/<id>.sh`. A seat outlives a session, so a later one could
// read it. The scan in `CX-SERVERS` and `TestSession_ToolServerSecrets` looks for it
// (measured on 0.180.0; the file was there before this line was).
const seatSettings = `cli_auth_credentials_store = "file"
check_for_update_on_startup = false
web_search = "disabled"

[features]
plugins = false
apps = false
image_generation = false
shell_snapshot = false
`

// newSeatID is random and says nothing of the account.
func newSeatID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails (crypto/rand)
	return hex.EncodeToString(b[:])
}

// isSeatID reports whether name has the shape newSeatID gives. Anything else in
// the seats folder is not ours to remove.
func isSeatID(name string) bool {
	b, err := hex.DecodeString(name)
	return err == nil && len(b) == 16 && hex.EncodeToString(b) == name
}

// makeSeat creates an empty seat at dir, which must not exist.
func makeSeat(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	return seatFolders(dir)
}

func seatFolders(dir string) error {
	for _, name := range []string{homeName, codexName, tmpName} {
		if err := privfs.MkdirAll(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// writeSettings writes the seat's settings file. project is a session's working
// folder, "" for a sign-in. It is written down as untrusted, because Codex would
// otherwise trust it by itself, and the project's own Codex configuration could then
// start a tool server or open terminals (measured).
//
// c is nil but in `muster compat`.
func writeSettings(dir, project string, c *candidate) error {
	text := seatSettings
	if project != "" {
		text += "\n[projects." + tomlString(project) + "]\ntrust_level = \"untrusted\"\n"
	}
	return privfs.WriteFile(filepath.Join(dir, codexName, settingsName), []byte(c.settingsOf(text)))
}

// tomlString writes s, which is UTF-8, as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// emptySeat removes everything in the seat except its sign-in file, and makes its
// folders again. Nothing in a seat is trusted: a session's tools can write there,
// so no link is followed. The caller has made sure that no process uses the seat. It
// stops between two things when ctx ends: a session can fill a seat with a great many.
func emptySeat(ctx context.Context, dir string, remove func(string) error) error {
	if err := emptyFolder(ctx, dir, func(e string) error {
		path := filepath.Join(dir, e)
		if e != codexName || !isFolder(path) {
			return removeTree(ctx, path, remove)
		}
		return emptyFolder(ctx, path, func(e string) error {
			path := filepath.Join(path, e)
			if fi, err := os.Lstat(path); e == signInName && err == nil && fi.Mode().IsRegular() {
				return nil
			}
			return removeTree(ctx, path, remove)
		})
	}); err != nil {
		return err
	}
	return seatFolders(dir)
}

// treeMaxPath is where removeTree no longer goes down by path. What is deeper goes in one
// step, which the system does without a path.
const treeMaxPath = 900

// removeTree removes path and all below it, and follows no link. remove removes one thing.
func removeTree(ctx context.Context, path string, remove func(string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if isFolder(path) && len(path) < treeMaxPath {
		if err := emptyFolder(ctx, path, func(e string) error { return removeTree(ctx, filepath.Join(path, e), remove) }); err != nil {
			return err
		}
	}
	return remove(path)
}

// emptyFolder calls remove for each entry of a real folder, and goes on past one
// that fails, until ctx ends.
func emptyFolder(ctx context.Context, dir string, remove func(name string) error) error {
	if !isFolder(dir) {
		return fmt.Errorf("codex: a seat's folder is missing or is not a folder")
	}
	// A tool may have closed it; it is this user's.
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := remove(e.Name()); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// isFolder is true for a folder and false for a link to one.
func isFolder(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.IsDir()
}

// signIn is what the outside of a seat's sign-in file says.
type signIn int

const (
	// signInUnknown: the file could not be looked at, so nothing is claimed.
	signInUnknown signIn = iota
	signInThere
	// signInGone: no file, or one that is not a plain file of this user that is
	// closed to others.
	signInGone
)

// lookAtSignIn judges the sign-in file without opening it.
func lookAtSignIn(dir string) signIn {
	home, err := os.Lstat(filepath.Join(dir, codexName))
	if err == nil && !home.IsDir() {
		return signInGone // a link: whatever is behind it is not this seat's
	}
	fi, err := os.Lstat(filepath.Join(dir, codexName, signInName))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return signInGone
	case err != nil:
		return signInUnknown
	case !fi.Mode().IsRegular() || !ownedAndClosed(fi):
		return signInGone
	}
	return signInThere
}
