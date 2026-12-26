package sandbox

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// probeMain is what a confined child runs: one operation, and one line that says
// what the kernel answered. The tests read the line, so a probe that could not
// tell "refused" from "broken" would let a broken test pass.
func probeMain(args []string) int {
	if len(args) == 0 {
		fmt.Println("error: no check named")
		return 2
	}
	fmt.Println(runProbe(args[0], args[1:]))
	return 0
}

var errnoNames = map[syscall.Errno]string{
	syscall.EACCES: "EACCES", syscall.EPERM: "EPERM", syscall.ENOSYS: "ENOSYS",
	syscall.ENOENT: "ENOENT", syscall.EXDEV: "EXDEV", syscall.EISCONN: "EISCONN",
	syscall.EAFNOSUPPORT: "EAFNOSUPPORT", syscall.ECONNREFUSED: "ECONNREFUSED",
	syscall.EINVAL: "EINVAL", syscall.ESRCH: "ESRCH",
}

// verdict is "ok", or the name of the errno the operation failed with.
func verdict(err error) string {
	if err == nil {
		return "ok"
	}
	var e syscall.Errno
	if errors.As(err, &e) {
		if n, ok := errnoNames[e]; ok {
			return n
		}
		return "errno=" + strconv.Itoa(int(e))
	}
	return "error: " + err.Error()
}

func rawErr(e syscall.Errno) error {
	if e == 0 {
		return nil
	}
	return e
}

func runProbe(check string, a []string) string {
	arg := func(i int) string {
		if i < len(a) {
			return a[i]
		}
		return ""
	}
	port := func(i int) int { n, _ := strconv.Atoi(arg(i)); return n }
	switch check {
	case "read":
		_, err := os.ReadFile(arg(0))
		return verdict(err)
	case "write":
		return verdict(os.WriteFile(arg(0), []byte("x"), 0o600))
	case "list":
		_, err := os.ReadDir(arg(0))
		return verdict(err)
	case "fsops":
		return fsops(arg(0))
	case "unix":
		fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err != nil {
			return "socket:" + verdict(err)
		}
		defer syscall.Close(fd)
		return "connect:" + verdict(syscall.Connect(fd, &syscall.SockaddrUnix{Name: arg(0)}))
	case "abstract":
		fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err != nil {
			return "socket:" + verdict(err)
		}
		defer syscall.Close(fd)
		return "connect:" + verdict(syscall.Connect(fd, &syscall.SockaddrUnix{Name: "@" + arg(0)}))
	case "socketpair":
		fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err == nil {
			syscall.Close(fds[0])
			syscall.Close(fds[1])
		}
		return verdict(err)
	case "socketpair-dgram":
		fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
		if err == nil {
			syscall.Close(fds[0])
			syscall.Close(fds[1])
		}
		return verdict(err)
	case "tcp":
		fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
		if err != nil {
			return "socket:" + verdict(err)
		}
		defer syscall.Close(fd)
		return "connect:" + verdict(syscall.Connect(fd, &syscall.SockaddrInet4{Port: port(0), Addr: [4]byte{127, 0, 0, 1}}))
	case "udp":
		fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0)
		if err == nil {
			syscall.Close(fd)
		}
		return verdict(err)
	case "udp6":
		fd, err := syscall.Socket(syscall.AF_INET6, syscall.SOCK_DGRAM, 0)
		if err == nil {
			syscall.Close(fd)
		}
		return verdict(err)
	case "netlink":
		fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW, syscall.NETLINK_ROUTE)
		if err == nil {
			syscall.Close(fd)
		}
		return verdict(err)
	case "serve": // bind, listen, accept one connection, answer it
		ln, err := net.Listen("tcp", "127.0.0.1:"+arg(0))
		if err != nil {
			return "listen:" + verdict(err)
		}
		defer ln.Close()
		fmt.Println("listening")
		if tl, ok := ln.(*net.TCPListener); ok {
			_ = tl.SetDeadline(time.Now().Add(10 * time.Second))
		}
		c, err := ln.Accept()
		if err != nil {
			return "accept:" + verdict(err)
		}
		defer c.Close()
		_, _ = io.WriteString(c, "pong")
		return "served"
	case "kill":
		return verdict(syscall.Kill(port(0), 0))
	case "shmget":
		_, _, e := syscall.Syscall(syscall.SYS_SHMGET, 0, 4096, 0o1600)
		return verdict(rawErr(e))
	case "mq_open":
		name := []byte("/muster-probe\x00")
		_, _, e := syscall.Syscall6(syscall.SYS_MQ_OPEN, uintptr(unsafe.Pointer(&name[0])), syscall.O_RDWR|syscall.O_CREAT, 0o600, 0, 0, 0)
		return verdict(rawErr(e))
	case "keyctl":
		_, _, e := syscall.Syscall6(syscall.SYS_KEYCTL, 0, 0, 0, 0, 0, 0)
		return verdict(rawErr(e))
	case "uring":
		_, _, e := syscall.Syscall(425, 4, 0, 0)
		return verdict(rawErr(e))
	case "ptrace":
		_, _, e := syscall.Syscall6(syscall.SYS_PTRACE, 16 /* PTRACE_ATTACH */, uintptr(port(0)), 0, 0, 0, 0)
		return verdict(rawErr(e))
	case "getlimit": // <pid>: only reads
		var l syscall.Rlimit
		return verdict(prlimit(port(0), nil, &l))
	case "setlimit": // <pid> <soft limit>: the hard limit stays
		var l syscall.Rlimit
		if err := prlimit(port(0), nil, &l); err != nil {
			return "read:" + verdict(err)
		}
		l.Cur = uint64(port(1))
		return verdict(prlimit(port(0), &l, nil))
	case "setpriority": // <selector> <id> <nice value>
		return verdict(syscall.Setpriority(port(0), port(1), port(2)))
	case "ioprio_set": // <selector> <id> <class>
		_, _, e := syscall.Syscall(syscall.SYS_IOPRIO_SET, uintptr(port(0)), uintptr(port(1)), uintptr(port(2)<<13))
		return verdict(rawErr(e))
	case "sched_setattr": // <pid> <nice value>: the ordinary policy
		attr := schedAttr{size: uint32(unsafe.Sizeof(schedAttr{})), nice: int32(port(1))}
		_, _, e := syscall.Syscall(sysSchedSetattr, uintptr(port(0)), uintptr(unsafe.Pointer(&attr)), 0)
		return verdict(rawErr(e))
	case "own-thread":
		return ownThread()
	case "status":
		b, err := os.ReadFile("/proc/self/status")
		if err != nil {
			return verdict(err)
		}
		var out []string
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "NoNewPrivs:") || strings.HasPrefix(l, "Seccomp:") {
				out = append(out, strings.Join(strings.Fields(l), " "))
			}
		}
		return strings.Join(out, "; ")
	case "pty":
		f, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
		if err != nil {
			return verdict(err)
		}
		defer f.Close()
		var unlock int32
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); e != 0 {
			return verdict(e)
		}
		const tiocgptpeer = 0x5441
		sfd, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), tiocgptpeer, uintptr(syscall.O_RDWR|syscall.O_NOCTTY))
		if e != 0 {
			return verdict(e)
		}
		syscall.Close(int(sfd))
		return "ok"
	case "env":
		return os.Getenv(arg(0))
	}
	return "error: unknown check " + check
}

// prlimit is prlimit64 for the number of open files.
func prlimit(pid int, set, old *syscall.Rlimit) error {
	_, _, e := syscall.Syscall6(syscall.SYS_PRLIMIT64, uintptr(pid), syscall.RLIMIT_NOFILE, uintptr(unsafe.Pointer(set)), uintptr(unsafe.Pointer(old)), 0, 0)
	return rawErr(e)
}

// schedAttr is struct sched_attr in its first published size, 48 bytes.
type schedAttr struct {
	size, policy              uint32
	flags                     uint64
	nice                      int32
	priority                  uint32
	runtime, deadline, period uint64
}

// ownThread makes, for a thread that is not the process's main one, the three calls a thread
// library makes with a thread's id: affinity, policy, parameters. Each keeps the
// value the thread already has.
func ownThread() string {
	runtime.LockOSThread() // so that the goroutine below runs on another thread
	defer runtime.UnlockOSThread()
	tid, done := make(chan int), make(chan struct{})
	defer close(done)
	go func() {
		runtime.LockOSThread()
		tid <- syscall.Gettid()
		<-done
	}()
	id := uintptr(<-tid)
	if int(id) == os.Getpid() { // that one is the main thread, so this one is not
		id = uintptr(syscall.Gettid())
	}
	var mask [128]byte
	n, _, e := syscall.Syscall(syscall.SYS_SCHED_GETAFFINITY, id, unsafe.Sizeof(mask), uintptr(unsafe.Pointer(&mask)))
	if e != 0 {
		return "sched_getaffinity:" + verdict(e)
	}
	if _, _, e := syscall.Syscall(syscall.SYS_SCHED_SETAFFINITY, id, n, uintptr(unsafe.Pointer(&mask))); e != 0 {
		return "sched_setaffinity:" + verdict(e)
	}
	var param int32
	if _, _, e := syscall.Syscall(syscall.SYS_SCHED_SETSCHEDULER, id, 0, uintptr(unsafe.Pointer(&param))); e != 0 {
		return "sched_setscheduler:" + verdict(e)
	}
	if _, _, e := syscall.Syscall(syscall.SYS_SCHED_SETPARAM, id, uintptr(unsafe.Pointer(&param)), 0); e != 0 {
		return "sched_setparam:" + verdict(e)
	}
	return "ok"
}

// fsops does inside dir what a build does: create, make a directory, rename
// across directories (the ABI 2 right), truncate, remove. Each failure names its
// step.
func fsops(dir string) string {
	step := func(name string, err error) string {
		if err != nil {
			return name + ":" + verdict(err)
		}
		return ""
	}
	file := filepath.Join(dir, "f")
	sub := filepath.Join(dir, "d")
	moved := filepath.Join(sub, "g")
	for _, s := range []string{
		step("create", os.WriteFile(file, []byte("data"), 0o600)),
		step("mkdir", os.Mkdir(sub, 0o700)),
		step("rename", os.Rename(file, moved)),
		step("truncate", os.Truncate(moved, 0)),
		step("symlink", os.Symlink("g", filepath.Join(sub, "l"))),
		step("remove", os.Remove(moved)),
		step("remove-link", os.Remove(filepath.Join(sub, "l"))),
		step("rmdir", os.Remove(sub)),
	} {
		if s != "" {
			return s
		}
	}
	return "ok"
}
