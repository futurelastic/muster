package sandbox

import (
	"os"
	"path/filepath"
	"strings"
)

// What a session could change by writing (muster #631, shared by the drivers since
// muster #902). A file a driver trusts, a guard first of all, is judged by every
// place a write could change what its path reads.

// PathsThrough lists path as written, every symbolic link it goes through (a
// directory on the way as much as the file), and where it ends up. Whoever can
// write at any of them can change what the path reads.
func PathsThrough(path string) []string {
	out := []string{filepath.Clean(path)}
	split := func(p string) (string, []string) {
		root := filepath.VolumeName(p) + string(filepath.Separator)
		rest := strings.TrimPrefix(filepath.Clean(p), root)
		if rest == "" {
			return root, nil
		}
		return root, strings.Split(rest, string(filepath.Separator))
	}
	at, rest := split(path)
	for hops := 0; len(rest) > 0 && hops < 40; {
		next := filepath.Join(at, rest[0])
		rest = rest[1:]
		info, err := os.Lstat(next)
		if err != nil {
			break
		}
		if info.Mode()&os.ModeSymlink == 0 {
			at = next
			continue
		}
		hops++
		out = append(out, next)
		target, err := os.Readlink(next)
		if err != nil {
			break
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(at, target)
		}
		target = filepath.Join(append([]string{target}, rest...)...)
		out = append(out, target)
		at, rest = split(target)
	}
	return append(out, ResolvePath(path))
}

// CoversAny reports whether any of the paths is one of the roots or lies in one.
// Roots are compared as written and resolved, and by the directory itself too, so a
// file system that ignores case does not hide a match.
func CoversAny(roots, paths []string) bool {
	for _, root := range roots {
		if root == "" {
			continue
		}
		info, statErr := os.Stat(root)
		for _, p := range paths {
			if CoversOrIs(filepath.Clean(root), p) || CoversOrIs(ResolvePath(root), p) {
				return true
			}
			if statErr != nil {
				continue
			}
			for at := p; ; at = filepath.Dir(at) {
				if here, err := os.Stat(at); err == nil && os.SameFile(info, here) {
					return true
				}
				if at == filepath.Dir(at) {
					break
				}
			}
		}
	}
	return false
}
