package keeper

import (
	"errors"
	"os"
)

// End stops the keeper in dir and its agent, and returns nil only once nothing of
// them runs, so that the caller may remove what they used.
//
// Stop alone is not enough: a keeper that is found gone proves nothing of its
// agent, and only the next start of a keeper in that directory settles it (ADR 890
// § 5). So where no exit was recorded, one is started there, on a program that ends
// at once. socket is SocketPath for dir; exe is the service binary, "" for the
// running one. A dir that does not exist held nothing.
func End(dir, socket, exe string) error {
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := Stop(dir); err != nil {
		return err
	}
	st, _, err := Inspect(dir)
	if err == nil && st == Ended {
		return nil
	}
	// No keeper got as far as starting an agent, it was in another boot, or the keeper
	// showed that all of it ended. One started now would write over that answer.
	if clear, err := Cleared(dir); err == nil && clear {
		return nil
	}
	if _, err := Start(StartOptions{Dir: dir, Socket: socket, Argv: []string{"/bin/sh", "-c", ":"}, Exe: exe}); err != nil {
		return err
	}
	return Stop(dir)
}
