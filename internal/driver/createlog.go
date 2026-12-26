package driver

import (
	"context"
	"sync"
	"time"
)

// createKeep is how long a create's idempotency key is remembered, as on the other
// runtimes. The memory does not outlive the service.
const createKeep = 10 * time.Minute

// Created is what a completed create answered.
type Created struct {
	ID     string
	Digest string
	At     time.Time
}

// CreateLog makes one idempotency key one session: a repeat of a key whose create
// still runs waits for it, and a create that failed frees its key. The zero value
// is ready.
type CreateLog struct {
	mu      sync.Mutex
	kept    map[string]Created
	running map[string]chan struct{}
}

// Begin claims key, or returns what it was first answered. release must be called.
func (l *CreateLog) Begin(ctx context.Context, key string, now time.Time) (prior *Created, release func(), err error) {
	for {
		l.mu.Lock()
		for k, c := range l.kept {
			if now.Sub(c.At) > createKeep {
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
				l.running, l.kept = map[string]chan struct{}{}, map[string]Created{}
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

// Done records what the create under key answered.
func (l *CreateLog) Done(key string, c Created) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.kept[key] = c
}
