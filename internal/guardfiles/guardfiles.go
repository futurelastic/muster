// Package guardfiles handles the files of an operator's guard: the program that
// judges every tool call of a session, with what it needs beside it. The drivers
// that require a guard judge the files the same way, and give each session a copy
// in a folder of its own, so the operator can replace the guard under a running
// session and the next start takes the new one.
package guardfiles

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sandbox"
)

// maxBytes bounds one guard file, so that a wrong path is not copied into every
// session.
const maxBytes = 64 << 20

// Set is a guard as the config file names it. Every path is absolute.
type Set struct {
	// Program is the guard itself.
	Program string
	// Files are what the program needs beside it, such as its rules. Each is copied
	// into the program's folder under its own name.
	Files []string
}

func (s Set) paths() []string { return append([]string{s.Program}, s.Files...) }

// Check says why the files cannot be used, or "". executable asks that the program
// can be run. The text is the end of a sentence for a person and names a file by
// its last part only. A set that names no program is the caller's to refuse.
func (s Set) Check(executable bool) string {
	seen := map[string]bool{}
	for i, p := range s.paths() {
		name := filepath.Base(p)
		if !filepath.IsAbs(p) {
			return "a path of its guard is not absolute"
		}
		if seen[name] {
			return fmt.Sprintf("two files of its guard have the name %q, and they are copied into one folder", clip(name))
		}
		seen[name] = true
		fi, err := os.Stat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return fmt.Sprintf("its guard is missing the file %q", clip(name))
		case err != nil:
			return fmt.Sprintf("its guard's file %q cannot be read", clip(name))
		case !fi.Mode().IsRegular():
			return fmt.Sprintf("its guard's %q is not a file", clip(name))
		case fi.Size() > maxBytes:
			return fmt.Sprintf("its guard's file %q is larger than %d MiB", clip(name), maxBytes>>20)
		case !trustedOwner(fi):
			return fmt.Sprintf("its guard's file %q is not trusted: it belongs to another user, or everybody can write it", clip(name))
		case i == 0 && executable && runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0:
			return fmt.Sprintf("its guard's program %q cannot be run", clip(name))
		}
	}
	return ""
}

// Through is every place a write could change what the next start copies.
func (s Set) Through() []string {
	var out []string
	for _, p := range s.paths() {
		out = append(out, sandbox.PathsThrough(p)...)
	}
	return out
}

// CopyTo puts the files into dir, which must not exist, the program with programMode
// and the others read-only, and returns the program's path there.
func (s Set) CopyTo(dir string, programMode fs.FileMode) (string, error) {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	for i, p := range s.paths() {
		mode := fs.FileMode(0o400)
		if i == 0 {
			mode = programMode
		}
		if err := copyFile(p, filepath.Join(dir, filepath.Base(p)), mode); err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, filepath.Base(s.Program)), nil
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
	n, err := io.Copy(out, io.LimitReader(in, maxBytes+1))
	if err == nil && n > maxBytes {
		err = errors.New("a guard file is too large")
	}
	if err == nil {
		err = out.Chmod(mode)
	}
	return errors.Join(err, out.Close())
}

// clip keeps a name from outside to 80 bytes of plain characters.
func clip(s string) string {
	out := make([]byte, 0, 80)
	for i := 0; i < len(s) && len(out) < 80; i++ {
		if c := s[i]; c > ' ' && c < 0x7f {
			out = append(out, c)
		}
	}
	return string(out)
}
