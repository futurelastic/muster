//go:build !linux

package keeper

// canReap says whether a keeper can be the reaper of its agent's tree here. Only
// Linux has such a thing; Start answers ErrUnsupported to a caller that asks for it.
const canReap = false

func becomeReaper() error { return ErrUnsupported }

type reaper struct{ exited chan Exit }

func reapAgent(*agentProc) *reaper { return nil }

func (*reaper) clear() bool { return false }
