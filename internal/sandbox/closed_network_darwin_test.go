package sandbox

import (
	"context"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// What a closed network reaches on a real macOS (muster #952): the platform's
// "localhost" includes this machine's own network addresses, and no profile rule
// narrows it. The owner accepted that, and spec §2.1 says it. This holds both
// halves: what a closed session reaches, and why the rule cannot be stricter.
func TestClosedNetwork_CountsThisMachinesOwnAddressesAsLoopback(t *testing.T) {
	needLabel(t)
	dir := ResolvePath(t.TempDir())
	plan := &Plan{Network: fleet.SandboxNetworkClosed, Write: []string{dir},
		Read: append([]string{dir, filepath.Dir(self(t))}, SystemReadRoots...)}
	connect := func(address string) string {
		t.Helper()
		argv, err := plan.WrapInline([]string{self(t), "__dial", address})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("the confined connect did not run: %v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// The log is public, so a failure names a target and never its address.
	for _, to := range []struct{ name, host string }{
		{"IPv4 loopback", "127.0.0.1"},
		{"IPv6 loopback", "::1"},
		{"this machine's own IPv4 address", ownIPv4(t)},
	} {
		// The kernel completes the handshake from the backlog, so nothing accepts.
		ln, err := net.Listen("tcp", net.JoinHostPort(to.host, "0"))
		if err != nil {
			t.Fatalf("%s: no listener", to.name)
		}
		t.Cleanup(func() { _ = ln.Close() })
		if got := connect(ln.Addr().String()); got != "connected" {
			t.Errorf("%s: a closed session got %q, want connected", to.name, got)
		}
	}

	// 192.0.2.1 is reserved for documentation, so it is on no machine. Only a
	// policy answers EPERM: without one the connect leaves, and times out.
	if got := connect("192.0.2.1:80"); got != syscall.EPERM.Error() {
		t.Errorf("an address off this machine: a closed session got %q, want %q", got, syscall.EPERM.Error())
	}

	// Why the machine's own addresses cannot be refused by name: a rule takes no
	// numeric host. If this starts to parse, the limit is worth another look.
	const numeric = `(version 1)(allow default)(allow network-outbound (remote ip "127.0.0.1:*"))`
	out, err := exec.Command(ExecPath, "-p", numeric, "/usr/bin/true").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "host must be * or localhost") {
		t.Errorf("a rule naming a numeric host: error %v, output %q; want the parser to refuse the host", err, out)
	}
}

// ownIPv4 is one address of this machine that is not loopback.
func ownIPv4(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsGlobalUnicast() {
			return n.IP.String()
		}
	}
	t.Fatal("this machine has no IPv4 address but loopback")
	return ""
}
