package codex

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sandbox"
)

// The guard (ADR 901 § 2) is the operator's program that judges every tool call of a
// session before it runs. A session without a working one is refused.
//
// Each start gives the session a copy, in a folder of its own that the session can
// read and run and not write. So the operator can replace the guard under a running
// session, and the next start takes the new one.

// Guard is the operator's guard, as the config file names it. Every path is absolute.
type Guard struct {
	// Program is what Codex's hook runs, with no argument.
	Program string
	// Files are what the program needs beside it, such as its rules. Each is copied
	// into the program's folder under its own name.
	Files []string
}

const (
	guardName = "guard"
	// guardMaxBytes bounds one guard file, so that a wrong path is not copied into
	// every session.
	guardMaxBytes = 64 << 20
	// guardTimeout is how long one hook may take, in seconds. One that takes longer
	// has failed, and a failed hook blocks.
	guardTimeout = 30
	// probeWord opens the prompt that asks the guard to prove itself, and proofWord
	// its answer.
	probeWord = "GUARD-PROBE"
	proofWord = "GUARD-OK"
)

func (g Guard) paths() []string { return append([]string{g.Program}, g.Files...) }

// CheckGuard says why the guard cannot be used, or "". The text is the end of a
// sentence for a person and names a file by its last part only.
func CheckGuard(g Guard) string {
	if g.Program == "" {
		return "no guard is configured: `codex.guard.program` must name the program that judges every tool call"
	}
	seen := map[string]bool{}
	for i, p := range g.paths() {
		name := filepath.Base(p)
		if !filepath.IsAbs(p) {
			return "a path of its guard is not absolute"
		}
		if seen[name] {
			return fmt.Sprintf("two files of its guard have the name %q, and they are copied into one folder", clip(name, 80))
		}
		seen[name] = true
		fi, err := os.Stat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return fmt.Sprintf("its guard is missing the file %q", clip(name, 80))
		case err != nil:
			return fmt.Sprintf("its guard's file %q cannot be read", clip(name, 80))
		case !fi.Mode().IsRegular():
			return fmt.Sprintf("its guard's %q is not a file", clip(name, 80))
		case fi.Size() > guardMaxBytes:
			return fmt.Sprintf("its guard's file %q is larger than %d MiB", clip(name, 80), guardMaxBytes>>20)
		case !trustedOwner(fi):
			return fmt.Sprintf("its guard's file %q is not trusted: it belongs to another user, or everybody can write it", clip(name, 80))
		case i == 0 && runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0:
			return fmt.Sprintf("its guard's program %q cannot be run", clip(name, 80))
		}
	}
	return ""
}

// through is every place a write could change what the next start copies.
func (g Guard) through() []string {
	var out []string
	for _, p := range g.paths() {
		out = append(out, sandbox.PathsThrough(p)...)
	}
	return out
}

// copyTo puts the guard into dir, which must not exist, and returns the program's
// path there.
func (g Guard) copyTo(dir string) (string, error) {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	for i, p := range g.paths() {
		mode := fs.FileMode(0o400)
		if i == 0 {
			mode = 0o500
		}
		if err := copyFile(p, filepath.Join(dir, filepath.Base(p)), mode); err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, filepath.Base(g.Program)), nil
}

func copyFile(from, to string, mode fs.FileMode) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := privfs.OpenExcl(to)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(in, guardMaxBytes+1))
	if err == nil && n > guardMaxBytes {
		err = errors.New("a guard file is too large")
	}
	if err == nil {
		err = out.Chmod(mode)
	}
	return errors.Join(err, out.Close())
}

// threadConfig is the `config` of every thread this driver starts. It is built here
// and nowhere else, so the guard and the probe that proves it are never sent apart:
// both are the one program, both block when it fails, and the trust Codex would
// otherwise ask a person for is given to them. A thread without it runs unguarded and
// says nothing (measured).
//
// The program gets a small environment of its own, and not the session's: a script
// language reads start-up files from the home, which the session's tools can write.
func threadConfig(program string) map[string]any {
	hook := map[string]any{"type": "command", "command": guardCommand(program), "timeout": guardTimeout, "onFailure": "block"}
	return map[string]any{
		"hooks": map[string]any{
			"PreToolUse":       []any{map[string]any{"matcher": ".*", "hooks": []any{hook}}},
			"UserPromptSubmit": []any{map[string]any{"hooks": []any{hook}}},
		},
		"bypass_hook_trust": true,
		// Text typed into an open terminal does not reach the hook (measured).
		"features": map[string]any{"unified_exec_tty": false},
	}
}

func guardCommand(program string) string {
	return "/usr/bin/env -i PATH=" + systemPath() + " LANG=C.UTF-8 HOME=" + shellQuote(filepath.Dir(program)) + " " + shellQuote(program)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
