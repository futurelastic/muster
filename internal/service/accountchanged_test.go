package service

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// muster #735: the service's loop around the driver's automatic answer to the
// account-changed dialog. What the driver answers is tested beside it.

type continuingDriver struct {
	stub.Driver
	mu      sync.Mutex
	passes  int
	results []driver.AccountChangeResult
	err     error
}

func (d *continuingDriver) ContinueAccountChanges(context.Context) ([]driver.AccountChangeResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.passes++
	out := d.results
	d.results = nil
	return out, d.err
}

func (d *continuingDriver) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.passes
}

func continuingService(t *testing.T, on bool) (*Service, *continuingDriver) {
	t.Helper()
	svc := New("testbox")
	d := &continuingDriver{}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	// A driver without the capability is passed over.
	if err := svc.RegisterLocalDriver("plain", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	svc.accountChanged.every = time.Millisecond
	svc.SetAccountChangedContinue(on)
	t.Cleanup(func() { _ = svc.Close() })
	return svc, d
}

func waitForPasses(t *testing.T, d *continuingDriver, n int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); d.count() < n; {
		if time.Now().After(deadline) {
			t.Fatalf("%d passes, want %d", d.count(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestAccountChangedAskStartsNoLoop(t *testing.T) {
	svc, d := continuingService(t, false)
	svc.WatchAccountChanged()
	if svc.accountChanged.done != nil {
		t.Fatal("a loop started")
	}
	if n := d.count(); n != 0 {
		t.Fatalf("%d passes", n)
	}
}

func TestAccountChangedLoopRunsWithNoSubscriberAndStops(t *testing.T) {
	svc, d := continuingService(t, true)
	svc.WatchAccountChanged()
	svc.WatchAccountChanged() // one loop, however often it is asked for
	waitForPasses(t, d, 3)
	svc.StopAccountChanged()
	after := d.count()
	time.Sleep(20 * time.Millisecond)
	if n := d.count(); n != after {
		t.Fatalf("%d passes after the stop", n-after)
	}
	svc.WatchAccountChanged()
	time.Sleep(20 * time.Millisecond)
	if n := d.count(); n != after {
		t.Fatal("it started again after the stop")
	}
}

func TestAccountChangedWaitsForTheReconcile(t *testing.T) {
	svc, d := continuingService(t, true)
	svc.SetReconciling(true)
	svc.accountChangedStep(context.Background())
	if n := d.count(); n != 0 {
		t.Fatalf("%d passes while reconciling", n)
	}
	svc.SetReconciling(false)
	svc.accountChangedStep(context.Background())
	if n := d.count(); n != 1 {
		t.Fatalf("%d passes after it, want 1", n)
	}
}

func TestAccountChangedLogsEachResultAndAStandingErrorOnce(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	svc, d := continuingService(t, true)
	d.results = []driver.AccountChangeResult{
		{ID: "alpha", Outcome: fleet.OutcomeSubmitted},
		{ID: "beta", Reason: driver.AccountChangeOtherAccount},
	}
	d.err = errors.New("the multiplexer did not answer")
	svc.accountChangedStep(context.Background())
	svc.accountChangedStep(context.Background())

	got := out.String()
	for _, want := range []string{
		`session "alpha" (stub) continued, outcome submitted`,
		`session "beta" (stub) left on the dialog for a person: other-account`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("log has no %q:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "the multiplexer did not answer"); n != 1 {
		t.Errorf("the standing error was logged %d times", n)
	}
}
