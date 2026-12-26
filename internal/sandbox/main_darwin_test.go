package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func init() {
	if len(os.Args) > 1 && os.Args[1] == "__headless" {
		runtime.LockOSThread() // main then runs on the main thread, and can end it
	}
}

// testMain lets the test binary be what a confined session starts.
func testMain(m *testing.M) int {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "__detach": // a program with nothing that ties it to who started it
			signal.Ignore(syscall.SIGTERM)
			cmd := exec.Command(os.Args[2], os.Args[3:]...)
			cmd.Env, cmd.Dir, cmd.SysProcAttr = []string{}, "/", &syscall.SysProcAttr{Setsid: true}
			if err := cmd.Start(); err != nil {
				fmt.Println(err)
				return 1
			}
			fmt.Println(cmd.Process.Pid)
			return 0
		case "__headless":
			go func() {
				for ; ; time.Sleep(10 * time.Millisecond) {
					_, _ = os.Stdout.WriteString(".")
				}
			}()
			const bsdthreadTerminate = 361
			_, _, _ = syscall.Syscall6(bsdthreadTerminate, 0, 0, 0, 0, 0, 0)
			return 3 // it came back, so the main thread did not end
		}
	}
	return m.Run()
}
