package main

import (
	"context"
	"log"
	"time"

	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/tmux"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/service"
)

// takeBaseline does what has to happen before the first request is accepted and
// before the service lists this machine's sessions on its own: a reconciling
// driver reads the baseline it will compare against and holds its records, and
// the window that refuses changes opens. Only then are stored holds released,
// because releasing one lists the runtime, and the watches on open requests read
// (muster #718), because they list it too. It reports whether there is a reconcile
// to run; without one, holds are released at once.
func takeBaseline(svc interface {
	SetReconciling(bool)
	StartHolds()
	StartStops()
}, localDriver driver.Driver) bool {
	_, reconciles := localDriver.(interface {
		Reconcile(context.Context) (tmux.Reconciliation, error)
	})
	if reconciles {
		if b, ok := localDriver.(interface{ BeginReconcile() }); ok {
			b.BeginReconcile()
		}
		svc.SetReconciling(true)
	}
	svc.StartHolds()
	svc.StartStops()
	return reconciles
}

// What a diagnostic line keeps of text a session or a peer supplied, in bytes
// before any quoting (muster #759).
const (
	logPathMax     = 1024
	logPeerTextMax = 512
)

// finishStartup is the part of startup that runs after the listeners are open
// (muster #508), in the order it always ran: the reconcile (§12), the delivery
// lanes its result decides, the modules, and the sweep that records sessions that
// ended while the service was down.
//
// reconciled says the service held the record store and refused changes before
// the listeners opened (main did both); finishStartup lifts the refusal as soon
// as the reconcile's result is applied and the modules have been started, and
// before the sweep, which only reads. ctx is cancelled at shutdown: a reconcile
// then ends early, and nothing is started.
//
// Nothing here destroys anything: §12 rule 4 is as absolute as it was, and the
// only change is where in the process's life this runs.
func finishStartup(ctx context.Context, svc *service.Service, localDriver driver.Driver, reconciled bool, startedAt time.Time) {
	if rec, ok := localDriver.(interface {
		Reconcile(context.Context) (tmux.Reconciliation, error)
	}); ok {
		begun := time.Now()
		got, err := rec.Reconcile(ctx)
		if err != nil {
			log.Printf("muster: reconciliation failed after %dms: %v", driver.Millis(time.Since(begun)), err)
		} else {
			log.Printf("muster: reconciled — %s", got)
			// Orphans and disappearances are named individually. §12 rule 4
			// forbids acting on them, which makes reporting them the entire
			// value: a session this service cannot explain is one for a
			// human to look at, and a human cannot look at a count.
			for _, s := range got.Orphaned {
				log.Printf("muster:   orphaned %q cwd=%s (%s)", s.ID,
					logtext.Field(logtext.Clip(string(s.Cwd), logPathMax)), logtext.Text(s.State.Evidence, logPeerTextMax))
			}
			for _, s := range got.Vanished {
				log.Printf("muster:   vanished %q (%s)", s.ID, logtext.Text(s.State.Evidence, logPeerTextMax))
			}
			// #185: an adopted session's delivery lane stays, to be re-attached
			// when its module is ready; a vanished one's is closed and dropped.
			if lr, ok := localDriver.(interface{ ReconcileLanes(tmux.Reconciliation) }); ok {
				lr.ReconcileLanes(got)
			}
		}
	}
	if ctx.Err() != nil {
		return
	}

	// #185: start the delivery modules last among the startup work, without
	// blocking: each child comes up on its own schedule and a create that lands
	// first takes the built-in lane.
	if sm, ok := localDriver.(interface{ StartDeliveryModules() }); ok {
		sm.StartDeliveryModules()
	}
	if reconciled {
		svc.SetReconciling(false)
		log.Printf("muster: startup: changes to sessions are accepted (%dms after start)", driver.Millis(time.Since(startedAt)))
	}

	// muster #714: a paced relaunch the last process left unfinished goes on, now
	// that the drivers are registered and what was found has been reconciled.
	svc.ResumeRelaunches()
	// muster #623: the usage-limit resume, after the reconcile for the same
	// reason: it sends to sessions.
	svc.ResumeQuota()
	// muster #735: continuing past the account-changed dialog, where the machine
	// is set to. It types into sessions, so it too waits for the reconcile.
	svc.WatchAccountChanged()

	// Sessions that ended while this service was down are found missing by
	// one complete local read, and get their closed-session record (#179).
	// Runs for every runtime, reconciling driver or not.
	sweepCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	svc.SweepLocal(sweepCtx)
	cancel()
	// muster #993: from here each live session's last state is kept no more
	// than about a minute old.
	svc.StartStateKeeper()
}
