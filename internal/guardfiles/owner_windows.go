package guardfiles

import "io/fs"

// trustedOwner: no runtime that needs a guard is offered on Windows.
func trustedOwner(fs.FileInfo) bool { return false }
