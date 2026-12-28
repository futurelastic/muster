package sandbox

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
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
		case "__dial": // one connect, reported by errno (closed_network_darwin_test.go)
			fmt.Println("result=" + dial(os.Args[2:]))
			return 0
		case "__listen": // one connection taken, reported line by line
			serveOne(os.Args[2])
			return 0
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

// dial makes one TCP connect with the socket calls themselves, so that the errno
// is the kernel's and an IPv4-mapped address stays on an IPv6 socket (the net
// package would dial it over IPv4). Arguments: family (4 or 6), address, port,
// zone index, and the text the listener greets with ("-" reads nothing).
//
// "EPERM" is the profile refusing. Any other failure says nothing about the
// profile.
func dial(args []string) string {
	ip := net.ParseIP(args[1])
	port, _ := strconv.Atoi(args[2])
	zone, _ := strconv.Atoi(args[3])
	family, to := syscall.AF_INET, syscall.Sockaddr(nil)
	if args[0] == "6" {
		a := &syscall.SockaddrInet6{Port: port, ZoneId: uint32(zone)}
		copy(a.Addr[:], ip.To16())
		family, to = syscall.AF_INET6, a
	} else {
		a := &syscall.SockaddrInet4{Port: port}
		copy(a.Addr[:], ip.To4())
		to = a
	}
	fd, err := syscall.Socket(family, syscall.SOCK_STREAM, 0)
	if err != nil {
		return "socket-" + errnoName(err)
	}
	defer func() { _ = syscall.Close(fd) }()
	if family == syscall.AF_INET6 {
		if err := syscall.SetsockoptInt(fd, syscall.IPPROTO_IPV6, syscall.IPV6_V6ONLY, 0); err != nil {
			return "v6only-" + errnoName(err)
		}
	}
	if err := syscall.Connect(fd, to); err != nil {
		return errnoName(err)
	}
	if args[4] == "-" {
		return "connected"
	}
	got := make([]byte, len(args[4]))
	for n := 0; n < len(got); {
		m, err := syscall.Read(fd, got[n:])
		if err != nil || m == 0 {
			return "no-greeting"
		}
		n += m
	}
	if string(got) != args[4] {
		return "other-listener"
	}
	return "connected"
}

func errnoName(err error) string {
	var no syscall.Errno
	if !errors.As(err, &no) {
		return err.Error()
	}
	for name, v := range map[string]syscall.Errno{
		"EPERM": syscall.EPERM, "EACCES": syscall.EACCES, "ECONNREFUSED": syscall.ECONNREFUSED,
		"EHOSTUNREACH": syscall.EHOSTUNREACH, "ENETUNREACH": syscall.ENETUNREACH,
		"ETIMEDOUT": syscall.ETIMEDOUT, "EADDRNOTAVAIL": syscall.EADDRNOTAVAIL,
		"EAFNOSUPPORT": syscall.EAFNOSUPPORT, "EINVAL": syscall.EINVAL, "EINTR": syscall.EINTR,
	} {
		if no == v {
			return name
		}
	}
	return "errno-" + strconv.Itoa(int(no))
}

// serveOne listens on an address, says which port it got, and greets one caller.
func serveOne(address string) {
	ln, err := net.Listen("tcp4", address)
	if err != nil {
		fmt.Println("listen=" + errnoName(err))
		return
	}
	defer func() { _ = ln.Close() }()
	fmt.Println("port=" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))
	_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(6 * time.Second))
	c, err := ln.Accept()
	if err != nil {
		fmt.Println("accept=" + errnoName(err))
		return
	}
	_, _ = c.Write([]byte("hi"))
	_ = c.Close()
	fmt.Println("accept=ok")
}
