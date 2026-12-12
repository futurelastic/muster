package service

import (
	"github.com/futurelastic/muster/internal/driver"

	fleet "github.com/futurelastic/muster"
)

// # ?machine= on the event plane (muster #574)
//
// A subscriber that names a machine wants that machine's frames and no other's,
// and the saving is not in dropping the frames of the rest — it is in not
// subscribing to the peers that were not asked for. So the filter acts twice:
//
//   - per subscriber, in publish and in the backlog replay (machineWants), the
//     same place every other filter decides what a subscriber is sent;
//   - on the peer lane, which streams only from the peers some fleet-scoped
//     subscriber wants (wantedPeers), and is restarted when a subscriber arrives
//     wanting one the running lane does not cover (peerSetCovers).
//
// The local lane is not narrowed: it is one in-process subscription per local
// runtime, shared by every subscriber, and the local list snapshot's coverage
// check depends on it watching everything (hub.coversLocal).

// machineWants reports whether f lets ev through on the machine it is about.
// An event with no machine is this machine's own. A resync is never filtered
// out, for the reason matchesFact gives: it is what tells a subscriber to refetch.
func (h *hub) machineWants(f driver.SubscribeFilter, ev fleet.Event) bool {
	if f.Machine == "" || ev.Kind == fleet.EventControlResync {
		return true
	}
	m := ev.Machine
	if m == "" {
		m = h.self
	}
	return m == f.Machine
}

// wantedPeers reports which peers the fleet-scoped subscribers need streamed:
// all of them when any such subscriber names no machine, else the machines they
// name (a subscriber naming this machine contributes none).
func (h *hub) wantedPeers() (all bool, set map[fleet.MachineId]struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	set = map[fleet.MachineId]struct{}{}
	for _, s := range h.subs {
		if s.scope != ScopeFleet {
			continue
		}
		switch s.filter.Machine {
		case "":
			return true, nil
		case h.self:
		default:
			set[s.filter.Machine] = struct{}{}
		}
	}
	return false, set
}

// peerSetCovers reports whether the peer lane as it was started streams from
// every peer the subscribers now want.
func (h *hub) peerSetCovers(wantAll bool, want map[fleet.MachineId]struct{}) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.peerAll {
		return true
	}
	if wantAll {
		return false
	}
	for m := range want {
		if _, ok := h.peerSet[m]; !ok {
			return false
		}
	}
	return true
}

// peerWanted reports whether the lane being started should stream from m.
func peerWanted(all bool, set map[fleet.MachineId]struct{}, m fleet.MachineId) bool {
	if all {
		return true
	}
	_, ok := set[m]
	return ok
}
