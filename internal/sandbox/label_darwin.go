//go:build darwin

package sandbox

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// The system behind label.go. sandbox_check is not a documented interface, like the
// profile language itself, so CheckLabel proves on this machine what the rule stands
// on, and no session starts where it does not hold.

// The three calls are taken from the system library without cgo, as the Go project's
// own system packages do it: an import, a jump to it in label_darwin_*.s, and the
// runtime's function for calling C.

//go:cgo_import_dynamic libc_sandbox_check sandbox_check "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_proc_listpids proc_listpids "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_sysctl sysctl "/usr/lib/libSystem.B.dylib"

//go:linkname syscall_syscall6 syscall.syscall6
func syscall_syscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

// The addresses of the jumps, set in label_darwin_*.s.
var sandboxCheckAddr, procListPidsAddr, sysctlAddr uintptr

const (
	// askHow asks for a service by its global name, and has nothing reported.
	askHow = 2 | 0x40000000
	// allPids is PROC_ALL_PIDS.
	allPids = 1
	// maxPids is far over the most processes the system allows.
	maxPids = 1 << 16
)

// The parts of struct kinfo_proc that are read. They are the same on both
// architectures (measured), and CheckLabel reads a process it knows with them.
const (
	kinfoSize    = 648
	kinfoStarted = 0  // seconds, then microseconds at 8
	kinfoFlag    = 32 // p_flag
	kinfoStat    = 36 // p_stat
	kinfoPid     = 40 // p_pid

	flagExiting = 0x2000 // P_WEXIT
	statZombie  = 5      // SZOMB
)

// darwinTable is this machine.
type darwinTable struct{ buf []int32 }

func (*darwinTable) self() int             { return os.Getpid() }
func (*darwinTable) now() time.Time        { return time.Now() }
func (*darwinTable) sleep(d time.Duration) { time.Sleep(d) }

func (*darwinTable) signal(pid int, sig syscall.Signal) { _ = syscall.Kill(pid, sig) }

func (t *darwinTable) list() ([]int, bool, error) {
	if t.buf == nil {
		t.buf = make([]int32, maxPids)
	}
	size := len(t.buf) * 4
	r, _, e := syscall_syscall6(procListPidsAddr, allPids, 0, uintptr(unsafe.Pointer(&t.buf[0])), uintptr(size), 0, 0)
	n := int(int32(r))
	if n <= 0 || n > size {
		return nil, false, fmt.Errorf("sandbox: the processes cannot be listed (%w)", e)
	}
	ids, whole := make([]int, 0, n/4), false
	for _, pid := range t.buf[:n/4] {
		ids = append(ids, int(pid))
		whole = whole || pid == 0 // the last of the live processes
	}
	return ids, whole && n < size, nil
}

func (*darwinTable) ask(pid int, label string) answer {
	// Nobody's name first. An ending process is refused both, so an unconfined one that
	// ends between the two would read as labelled the other way round (muster #929).
	other, mine := mayLookUp(pid, labelNobody), mayLookUp(pid, label)
	switch {
	case mine < 0 || other < 0:
		return cannotTell
	case mine == 1 && other == 0:
		return labelled
	}
	return notLabelled
}

// mayLookUp is 1 when the process may look the service up, 0 when its sandbox refuses
// it, and -1 when the system does not say.
func mayLookUp(pid int, service string) int {
	op, err := syscall.BytePtrFromString("mach-lookup")
	name, errName := syscall.BytePtrFromString(service)
	if err != nil || errName != nil {
		return -1
	}
	r, _, _ := syscall_syscall6(sandboxCheckAddr, uintptr(pid), uintptr(unsafe.Pointer(op)), askHow, uintptr(unsafe.Pointer(name)), 0, 0)
	runtime.KeepAlive(op)
	runtime.KeepAlive(name)
	switch int32(r) {
	case 0:
		return 1
	case 1:
		return 0
	}
	return -1
}

func (*darwinTable) look(pid int) (look, bool) {
	const ctlKern, kernProc, kernProcPid = 1, 14, 1
	mib := [4]int32{ctlKern, kernProc, kernProcPid, int32(pid)}
	var raw [kinfoSize]byte
	size := uintptr(len(raw))
	r, _, _ := syscall_syscall6(sysctlAddr, uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
		uintptr(unsafe.Pointer(&raw[0])), uintptr(unsafe.Pointer(&size)), 0, 0)
	runtime.KeepAlive(&mib)
	if int32(r) != 0 || size != kinfoSize || int32(binary.LittleEndian.Uint32(raw[kinfoPid:])) != int32(pid) {
		return look{}, false
	}
	return look{
		started: time.Unix(int64(binary.LittleEndian.Uint64(raw[kinfoStarted:])), int64(binary.LittleEndian.Uint32(raw[kinfoStarted+8:]))*1000),
		zombie:  raw[kinfoStat] == statZombie,
		exiting: binary.LittleEndian.Uint32(raw[kinfoFlag:])&flagExiting != 0,
	}, true
}

// EndLabelled stops every process that carries the label, with SIGTERM and then with
// SIGKILL, and reports whether none runs any more. false is "not shown", and may be
// asked again. An error means that the system's answers could not be used.
func EndLabelled(label string) (bool, error) {
	return (&labelEnder{processTable: &darwinTable{}, label: label}).end()
}

// KillLabelled kills the process, if it carries the label.
func KillLabelled(pid int, label string) {
	t := &darwinTable{}
	if isLabel(label) && pid > 1 && t.ask(pid, label) == labelled && t.ask(os.Getpid(), label) == notLabelled {
		t.signal(pid, syscall.SIGKILL)
	}
}

var labelChecked struct {
	sync.Mutex
	ok bool
}

// CheckLabel says why the end of a session cannot be shown by its label on this
// machine, nil when it can. It confines a throwaway process and ends it. An answer that
// it holds is kept for the life of this process.
func CheckLabel() error {
	labelChecked.Lock()
	defer labelChecked.Unlock()
	if labelChecked.ok {
		return nil
	}
	err := checkLabel()
	labelChecked.ok = err == nil
	return err
}

func checkLabel() (err error) {
	fail := func(what string) error {
		return errors.New("this macOS does not answer as it has to for the end of a session to be shown: " + what)
	}
	t, label := &darwinTable{}, NewLabel()
	plan := &Plan{Read: SystemReadRoots, Session: &SessionRules{Label: label, PreferenceDomain: label}}
	argv, err := plan.WrapInline([]string{"/bin/sleep", "60"})
	if err != nil {
		return err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = []string{}
	if err := cmd.Start(); err != nil {
		return fail("a confined process could not be started: " + err.Error())
	}
	collected := false
	defer func() {
		if !collected {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	pid := cmd.Process.Pid
	// become waits for the throwaway to reach a state.
	become := func(ok func() bool) bool {
		for begun := time.Now(); time.Since(begun) < 5*time.Second; time.Sleep(2 * time.Millisecond) {
			if ok() {
				return true
			}
		}
		return false
	}
	if !become(func() bool { return t.ask(pid, label) == labelled }) {
		return fail("a process does not show the label it was started with")
	}
	if t.ask(os.Getpid(), label) != notLabelled || t.ask(1, label) != notLabelled || t.ask(pid, NewLabel()) != notLabelled {
		return fail("a process shows a label it was not started with")
	}
	ids, whole, err := t.list()
	listed := false
	for _, id := range ids {
		listed = listed || id == pid
	}
	if err != nil || !whole || !listed {
		return fail("its list of processes is not whole")
	}
	before, ok := t.look(pid)
	if age := time.Since(before.started); !ok || before.exiting || before.zombie || age < 0 || age > time.Minute {
		return fail("a process that runs does not read as one")
	}
	_ = cmd.Process.Kill()
	if !become(func() bool {
		is, ok := t.look(pid)
		return ok && is.zombie && is.exiting && is.started.Equal(before.started)
	}) {
		return fail("a process that has ended and was not collected does not read as one")
	}
	_ = cmd.Wait()
	collected = true
	if is, ok := t.look(pid); ok && is.started.Equal(before.started) {
		return fail("a process that was collected is still there")
	}
	return nil
}
