//go:build windows

package grant

import (
	"os"
	"sync"
	"syscall"
	"testing"
	"time"
)

// muster #1009: on Windows a file another handle holds cannot always be opened,
// nor replaced by rename. The service, the doctor and `muster grant` read the
// stored grant with no lock held.

func aStoredGrant(t *testing.T) (*Store, Grant) {
	t.Helper()
	s := NewStore(t.TempDir())
	g, err := s.Replace(Grant{Refresh: "refresh", Access: "access"})
	if err != nil {
		t.Fatal(err)
	}
	return s, g
}

func TestStoreFile_ALoadWaitsForAHandleThatSharesNothing(t *testing.T) {
	s, _ := aStoredGrant(t)
	name, err := syscall.UTF16PtrFromString(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	held, err := syscall.CreateFile(name, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	f, perr := os.Open(s.Path())
	if perr == nil {
		_ = f.Close()
	}
	t.Logf("probe: a plain open while held: %v", perr)
	_, rerr := os.ReadFile(s.Path())
	t.Logf("probe: a plain read while held: %v", rerr)
	released := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		released <- syscall.CloseHandle(held)
	}()
	_, err = s.Load()
	if cerr := <-released; cerr != nil {
		t.Fatal(cerr)
	}
	if err != nil {
		t.Fatalf("load while the file was held = %v", err)
	}
}

func TestStoreFile_AWriteWaitsForAReaderOfTheGrant(t *testing.T) {
	s, g := aStoredGrant(t)
	held, err := os.Open(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		released <- held.Close()
	}()
	_, ok, werr := s.Update(g.Generation, func(g *Grant) { g.Access = "renewed" })
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	if werr != nil || !ok {
		t.Fatalf("write while the grant was open = %v, %v", ok, werr)
	}
}

// A renewal's write and a lock-free load, over and over.
func TestStoreFile_EveryLoadAndWriteSucceedWhileTheyRace(t *testing.T) {
	s, g := aStoredGrant(t)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	writes, failedWrites := 0, map[string]int{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			writes++
			if _, _, err := s.Update(g.Generation, func(g *Grant) { g.Access = "renewed" }); err != nil {
				failedWrites[err.Error()]++
			}
			// A writer that never paused would leave no reader a gap.
			time.Sleep(time.Millisecond)
		}
	}()
	loads, failedLoads := 0, map[string]int{}
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); loads++ {
		if _, err := s.Load(); err != nil {
			failedLoads[err.Error()]++
		}
	}
	close(stop)
	wg.Wait()
	t.Logf("%d loads, %d failed; %d writes, %d failed", loads, total(failedLoads), writes, total(failedWrites))
	if len(failedLoads) > 0 {
		t.Errorf("loads failed: %v", failedLoads)
	}
	if len(failedWrites) > 0 {
		t.Errorf("writes failed: %v", failedWrites)
	}
}

// total is the number of failures counted by message.
func total(by map[string]int) (n int) {
	for _, c := range by {
		n += c
	}
	return n
}
