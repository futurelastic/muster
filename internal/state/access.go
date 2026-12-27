package state

import "io/fs"

// ModeRepair is one mode a start puts back (muster #920): see RepairAccess.
type ModeRepair struct {
	Path     string
	From, To fs.FileMode
}
