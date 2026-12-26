package codex

import (
	"context"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
)

// createKeep is how long a create's idempotency key is remembered, as on the other
// runtimes. The memory does not outlive the service.
const createKeep = 10 * time.Minute

// created is what a completed create answered.
type created struct {
	id     string
	digest string
	at     time.Time
}

// createLog makes one key one session: a repeat of a key whose create still runs
// waits for it, and a create that failed frees its key.
type createLog struct {
	mu      sync.Mutex
	kept    map[string]created
	running map[string]chan struct{}
}

// begin claims key, or returns what it was first answered. release must be called.
func (l *createLog) begin(ctx context.Context, key string, now time.Time) (prior *created, release func(), err error) {
	for {
		l.mu.Lock()
		for k, c := range l.kept {
			if now.Sub(c.at) > createKeep {
				delete(l.kept, k)
			}
		}
		if c, ok := l.kept[key]; ok {
			l.mu.Unlock()
			return &c, func() {}, nil
		}
		wait, busy := l.running[key]
		if !busy {
			if l.running == nil {
				l.running, l.kept = map[string]chan struct{}{}, map[string]created{}
			}
			mine := make(chan struct{})
			l.running[key] = mine
			l.mu.Unlock()
			return nil, func() {
				l.mu.Lock()
				defer l.mu.Unlock()
				delete(l.running, key)
				close(mine)
			}, nil
		}
		l.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

func (l *createLog) done(key string, c created) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.kept[key] = c
}

// replay answers a repeat of a completed create with the session it made.
func (d *Driver) replay(key string, prior created, req fleet.Request) (fleet.Session, error) {
	if fleet.BodyChanged(prior.digest, req.BodyDigest) {
		return fleet.Session{}, fleet.KeyReusedError(key, d.machine)
	}
	s := d.find(prior.id)
	if s == nil {
		return fleet.Session{}, &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine, Reason: fleet.ReasonReplayOfEndedSession,
			Message: "create: the session this idempotency key made has been closed; use a new key for a new session"}
	}
	out := d.describe(s)
	out.Replayed = true
	return out, nil
}
