package privfs

import "io"

// A file that is replaced by rename while others read it (muster #1008, #1009).
// The replacement is atomic everywhere, but on Windows it and a read can refuse
// each other while they overlap. Open, ReadFile and Replace wait that out there
// (inuse_windows.go) and are the plain calls elsewhere. Both sides need them: a
// reader that uses os.Open still refuses a replacement, though only for as long
// as it holds the file.

// ReadFile is os.ReadFile for such a file.
func ReadFile(path string) ([]byte, error) {
	f, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}
