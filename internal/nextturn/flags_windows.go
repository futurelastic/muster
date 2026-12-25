package nextturn

// Windows has no named pipes in a directory, so an open there does not wait.
const (
	openNoWait  = 0
	openDirOnly = 0
)
