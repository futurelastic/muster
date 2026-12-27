package service

import (
	"context"
	"log"
	"maps"
	"slices"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Continuing past the account-changed dialog by itself (muster #735), for a
// machine whose configuration says to. The driver finds the dialog and decides
// whether it may be answered; the service only asks it to look, at an interval,
// whether or not any client is reading.

// accountChangedEvery is how often the sessions are looked at. It bounds how
// long a session stands on the dialog.
const accountChangedEvery = 15 * time.Second

type accountChangedWatch struct {
	mu     sync.Mutex
	on     bool
	closed bool
	every  time.Duration
	cancel context.CancelFunc
	done   chan struct{}
	// failed is the last error logged per runtime, so that one that stands is
	// said once. Only the loop reads and writes it.
	failed map[fleet.RuntimeId]string
}

// SetAccountChangedContinue turns the automatic answer on or off. It takes
// effect at WatchAccountChanged: call it before.
func (s *Service) SetAccountChangedContinue(on bool) {
	w := &s.accountChanged
	w.mu.Lock()
	defer w.mu.Unlock()
	w.on = on
}

// WatchAccountChanged starts the loop, when the setting is on. Call it once the
// drivers are registered and reconciled.
func (s *Service) WatchAccountChanged() {
	w := &s.accountChanged
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.on || w.closed || w.done != nil {
		return
	}
	every := w.every
	if every <= 0 {
		every = accountChangedEvery
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel, w.done = cancel, make(chan struct{})
	go s.accountChangedLoop(ctx, every, w.done)
}

// StopAccountChanged ends the loop and waits for it: from here no dialog is
// answered. An answer already being typed is finished first.
func (s *Service) StopAccountChanged() {
	w := &s.accountChanged
	w.mu.Lock()
	w.closed = true
	cancel, done := w.cancel, w.done
	w.mu.Unlock()
	if done != nil {
		cancel()
		<-done
	}
}

func (s *Service) accountChangedLoop(ctx context.Context, every time.Duration, done chan struct{}) {
	defer close(done)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		s.accountChangedStep(ctx)
		timer.Reset(every)
	}
}

// accountChangedStep looks once at every local runtime that can continue past
// the dialog. A peer applies its own machine's setting.
func (s *Service) accountChangedStep(ctx context.Context) {
	if reconciling, _ := s.Reconciling(); reconciling {
		return
	}
	type runtime struct {
		id fleet.RuntimeId
		c  driver.AccountChangeContinuer
	}
	s.mu.RLock()
	var all []runtime
	for _, rt := range slices.Sorted(maps.Keys(s.local)) {
		if c, ok := s.local[rt].(driver.AccountChangeContinuer); ok {
			all = append(all, runtime{rt, c})
		}
	}
	s.mu.RUnlock()

	w := &s.accountChanged
	for _, rt := range all {
		results, err := rt.c.ContinueAccountChanges(ctx)
		if ctx.Err() == nil {
			said := ""
			if err != nil {
				said = err.Error()
			}
			if said != "" && said != w.failed[rt.id] {
				log.Printf("muster: account changed: runtime %s: the sessions could not be looked at: %v (#735)", rt.id, err)
			}
			if w.failed == nil {
				w.failed = map[fleet.RuntimeId]string{}
			}
			w.failed[rt.id] = said
		}
		// A result carries no text of the dialog, so no address reaches the log.
		for _, r := range results {
			if r.Reason != "" {
				log.Printf("muster: account changed: session %q (%s) left on the dialog for a person: %s (#735)", r.ID, rt.id, r.Reason)
				continue
			}
			log.Printf("muster: account changed: session %q (%s) continued, outcome %s (#735)", r.ID, rt.id, r.Outcome)
		}
	}
}
