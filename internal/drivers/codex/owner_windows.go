package codex

import "io/fs"

// ownedAndClosed: the runtime is not offered on Windows, so nothing passes here.
func ownedAndClosed(fs.FileInfo) bool { return false }

func trustedOwner(fs.FileInfo) bool { return false }
