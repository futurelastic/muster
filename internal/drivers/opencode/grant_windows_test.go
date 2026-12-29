//go:build windows

package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/grant"
)

// muster #1009: a 1.x session's sign-in file is rewritten while its server reads
// it before every request.
//
// The runtime is another program and does not open files as Go does. It is built
// with Bun, whose open shares a file for reading, writing AND delete;
// openAsTheRuntime does the same. os.Open leaves delete out, and this driver
// reads the file itself too, so that reader is raced separately.

func openAsTheRuntime(path string) (*os.File, error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(name, syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func readAsTheRuntime(path string) error {
	f, err := openAsTheRuntime(path)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return fmt.Errorf("not JSON: %w", err)
	}
	if _, ok := entries[grant.ProviderOpenAI]; !ok {
		return errors.New("no sign-in in the file")
	}
	return nil
}

func aSessionWithASignIn(t *testing.T) (dir string, a grant.Access) {
	t.Helper()
	dir = t.TempDir()
	a = grant.Access{Token: "access", ExpiresAt: time.Now().Add(time.Hour), AccountID: "acct-1"}
	if err := writeSessionAuth(dir, a, true); err != nil {
		t.Fatal(err)
	}
	return dir, a
}

func TestAuthFile_AWriteWaitsForAReaderOfTheFile(t *testing.T) {
	for name, open := range map[string]func(string) (*os.File, error){
		"the runtime": openAsTheRuntime,
		"the service": os.Open,
	} {
		t.Run(name, func(t *testing.T) {
			dir, a := aSessionWithASignIn(t)
			held, err := open(authPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			released := make(chan error, 1)
			go func() {
				time.Sleep(100 * time.Millisecond)
				released <- held.Close()
			}()
			werr := writeSessionAuth(dir, a, false)
			if err := <-released; err != nil {
				t.Fatal(err)
			}
			if werr != nil {
				t.Fatalf("write while the file was open = %v", werr)
			}
		})
	}
}

func TestAuthFile_EveryReadAndWriteSucceedWhileTheyRace(t *testing.T) {
	for name, read := range map[string]func(dir string) error{
		"the runtime": func(dir string) error { return readAsTheRuntime(authPath(dir)) },
		"the service": func(dir string) error {
			if _, ok := readSessionAccess(dir); !ok {
				return errors.New("no access token read")
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, a := aSessionWithASignIn(t)
			stop := make(chan struct{})
			var wg sync.WaitGroup
			writes, failedWrites, firstWrite := 0, 0, ""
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
					if err := writeSessionAuth(dir, a, false); err != nil {
						failedWrites++
						if firstWrite == "" {
							firstWrite = err.Error()
						}
					}
					// A writer that never paused would leave no reader a gap.
					time.Sleep(time.Millisecond)
				}
			}()
			reads, failedReads := 0, map[string]int{}
			for end := time.Now().Add(2 * time.Second); time.Now().Before(end); reads++ {
				if err := read(dir); err != nil {
					failedReads[errText(err)]++
				}
			}
			close(stop)
			wg.Wait()
			t.Logf("%d reads, failed: %v; %d writes, %d failed", reads, failedReads, writes, failedWrites)
			if len(failedReads) > 0 {
				t.Errorf("reads failed: %v", failedReads)
			}
			if failedWrites > 0 {
				t.Errorf("%d writes failed, the first: %s", failedWrites, firstWrite)
			}
		})
	}
}
