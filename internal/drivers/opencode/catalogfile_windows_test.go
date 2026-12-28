//go:build windows

package opencode

import (
	"os"
	"sync"
	"syscall"
	"testing"
	"time"
)

// muster #1008: on Windows a file another handle holds cannot always be opened.

func aStoredList() *catalogSnapshot {
	return &catalogSnapshot{
		answer: catalogAnswer{ids: modelCatalog{"openai/gpt-a"}},
		readAt: time.UnixMilli(1_000_000).UTC(),
	}
}

func TestCatalogFile_AReadWaitsForAHandleThatSharesNothing(t *testing.T) {
	path := catalogFileIn(t.TempDir())
	if err := writeCatalogFile(path, aStoredList()); err != nil {
		t.Fatal(err)
	}
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	held, err := syscall.CreateFile(name, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		released <- syscall.CloseHandle(held)
	}()
	snap, err := readCatalogFile(path)
	if cerr := <-released; cerr != nil {
		t.Fatal(cerr)
	}
	if err != nil || snap == nil {
		t.Fatalf("read while the file was held = %v, %v", snap, err)
	}
}

// Another reader of the list, the doctor among them, must not cost the service
// its write.
func TestCatalogFile_AWriteWaitsForAReaderOfTheList(t *testing.T) {
	path := catalogFileIn(t.TempDir())
	if err := writeCatalogFile(path, aStoredList()); err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		released <- held.Close()
	}()
	werr := writeCatalogFile(path, aStoredList())
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	if werr != nil {
		t.Fatalf("write while the list was open = %v", werr)
	}
}

// The reader and the writer the failure was seen between: the stored list is
// replaced by rename while it is read.
func TestCatalogFile_EveryReadAndWriteSucceedWhileTheyRace(t *testing.T) {
	path := catalogFileIn(t.TempDir())
	if err := writeCatalogFile(path, aStoredList()); err != nil {
		t.Fatal(err)
	}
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
			if err := writeCatalogFile(path, aStoredList()); err != nil {
				failedWrites[errText(err)]++
			}
			// A writer that never paused would leave no reader a gap.
			time.Sleep(time.Millisecond)
		}
	}()
	reads, failedReads := 0, map[string]int{}
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); reads++ {
		if snap, err := readCatalogFile(path); err != nil || snap == nil {
			failedReads[errText(err)]++
		}
	}
	close(stop)
	wg.Wait()
	t.Logf("%d reads, failed: %v; %d writes, failed: %v", reads, failedReads, writes, failedWrites)
	if len(failedReads) > 0 {
		t.Errorf("reads failed: %v", failedReads)
	}
	if len(failedWrites) > 0 {
		t.Errorf("writes failed: %v", failedWrites)
	}
}

func errText(err error) string {
	if err == nil {
		return "no list"
	}
	if u, ok := err.(interface{ Unwrap() error }); ok {
		return u.Unwrap().Error()
	}
	return err.Error()
}
