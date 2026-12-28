package keeper

import (
	"errors"
	"testing"
)

// A write that succeeded says nothing about a refusal made after it was tried:
// the keeper stays blocked, and the service is not told otherwise (#988).

// blockedKeeper is a keeper with an attached connection and no disk. watching is
// set so that no goroutine goes looking for one.
func blockedKeeper(blocked bool) *keeper {
	return &keeper{cur: newConn(nil), blocked: blocked, watching: true}
}

func (k *keeper) refuseNow() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.setBlockedLocked(true)
}

// stillBlocked fails if the keeper, or what it has yet to tell the service, says
// the journal takes records.
func stillBlocked(t *testing.T, k *keeper) {
	t.Helper()
	if !k.blocked {
		t.Error("an older success cleared the blocked state of a newer refusal")
	}
	if told := k.cur.blocked; told != nil && !*told {
		t.Error("the service is to be told the journal takes records")
	}
}

func TestARecordOlderThanARefusalStaysBlocked(t *testing.T) {
	for name, before := range map[string]bool{"first refusal": false, "refused again": true} {
		t.Run(name, func(t *testing.T) {
			k := blockedKeeper(before)
			if !k.retry(func() error { k.refuseNow(); return nil }) {
				t.Fatal("retry = false for a record that was written")
			}
			stillBlocked(t, k)
		})
	}
}

func TestAProbeOlderThanARefusalStaysBlocked(t *testing.T) {
	k := blockedKeeper(true)
	k.lookAgain(func() error { k.refuseNow(); return nil })
	stillBlocked(t, k)
}

func TestASuccessNoRefusalFollowedUnblocks(t *testing.T) {
	for name, succeed := range map[string]func(*keeper){
		"a record": func(k *keeper) { k.retry(func() error { return nil }) },
		"a probe":  func(k *keeper) { k.lookAgain(func() error { return nil }) },
	} {
		t.Run(name, func(t *testing.T) {
			k := blockedKeeper(false)
			k.refuseNow()
			succeed(k)
			if told := k.cur.blocked; k.blocked || told == nil || *told {
				t.Errorf("blocked = %v, to be told %v; want false, false", k.blocked, told)
			}
		})
	}
}

func TestAProbeThatFailsChangesNothing(t *testing.T) {
	k := blockedKeeper(true)
	k.lookAgain(func() error { return errors.New("no room") })
	stillBlocked(t, k)
}
