package codex

import "io/fs"

const openNoWait = 0

// ownedAndClosed: the runtime is not offered on Windows, so nothing passes here.
func ownedAndClosed(fs.FileInfo) bool { return false }

func ownedByUs(fs.FileInfo) bool { return false }
