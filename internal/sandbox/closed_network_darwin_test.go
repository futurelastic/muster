package sandbox

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// What a closed network reaches on a real macOS (muster #952): the rendered
// profile, applied with sandbox-exec, and listeners on every address this
// machine has.

// netTarget is one address a confined child is asked to connect to. label is what
// the log says, because the log is public and an address says where it ran.
type netTarget struct {
	label, family, ip, port, zone, greeting string
}

// netTargets listens on loopback and on every address of this machine, on one
// port where the port is free, and adds the IPv4-mapped forms and one address
// elsewhere.
func netTargets(t *testing.T) []netTarget {
	t.Helper()
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	greeting := hex.EncodeToString(nonce)
	port := "0"
	listen := func(host string) (string, error) {
		ln, err := net.Listen("tcp", net.JoinHostPort(host, port))
		if err != nil {
			if ln, err = net.Listen("tcp", net.JoinHostPort(host, "0")); err != nil {
				return "", err
			}
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_, _ = c.Write([]byte(greeting))
				_ = c.Close()
			}
		}()
		return strconv.Itoa(ln.Addr().(*net.TCPAddr).Port), nil
	}
	var out []netTarget
	count := map[string]int{}
	add := func(kind, family, ip, zoneName string, zone int) {
		host := ip
		if zoneName != "" {
			host += "%" + zoneName
		}
		p, err := listen(host)
		if err != nil {
			t.Logf("no listener for a %s address: %v", kind, strings.ReplaceAll(err.Error(), ip, "<address>"))
			return
		}
		label := kind
		if !strings.HasPrefix(kind, "loop-") {
			count[kind]++
			label = fmt.Sprintf("%s-%d", kind, count[kind])
		}
		out = append(out, netTarget{label, family, ip, p, strconv.Itoa(zone), greeting})
		if family == "4" {
			out = append(out, netTarget{"mapped-" + label, "6", "::ffff:" + ip, p, "0", greeting})
		}
	}
	add("loop-v4", "4", "127.0.0.1", "", 0)
	if len(out) == 0 {
		t.Fatal("no listener on 127.0.0.1")
	}
	port = out[0].port
	add("loop-v6", "6", "::1", "", 0)
	ifs, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range ifs {
		addrs, err := i.Addrs()
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || i.Flags&net.FlagUp == 0 || n.IP.IsLoopback() {
				continue
			}
			switch {
			case n.IP.To4() != nil && !n.IP.IsLinkLocalUnicast():
				add("own-v4", "4", n.IP.To4().String(), "", 0)
			case n.IP.To4() != nil:
				add("own-v4-linklocal", "4", n.IP.To4().String(), "", 0)
			case n.IP.IsLinkLocalUnicast():
				add("own-v6-linklocal", "6", n.IP.String(), i.Name, i.Index)
			default:
				add("own-v6", "6", n.IP.String(), "", 0)
			}
		}
	}
	// Resolved here: a closed session can ask no resolver.
	if ips, err := net.DefaultResolver.LookupIP(t.Context(), "ip4", "example.com"); err == nil && len(ips) > 0 {
		out = append(out, netTarget{"off-host", "4", ips[0].String(), "80", "0", "-"})
	} else {
		t.Logf("no address off this machine: %v", err)
	}
	return out
}

// dialer runs a connect from inside a profile, or from outside every profile
// when profile is "".
func dialer(t *testing.T, profile string) func(netTarget) (string, bool) {
	t.Helper()
	exe := self(t)
	var file string
	if profile != "" {
		file = filepath.Join(t.TempDir(), "profile.sb")
		if err := os.WriteFile(file, []byte(profile), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return func(to netTarget) (string, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		argv := []string{exe, "__dial", to.family, to.ip, to.port, to.zone, to.greeting}
		if file != "" {
			argv = append([]string{"/usr/bin/sandbox-exec", "-f", file}, argv...)
		}
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Env = append(os.Environ(), "GODEBUG=asyncpreemptoff=1")
		raw, err := cmd.CombinedOutput()
		for _, line := range strings.Split(string(raw), "\n") {
			if r, ok := strings.CutPrefix(line, "result="); ok {
				return r, true
			}
		}
		if ctx.Err() != nil {
			return "timeout", true
		}
		// No report: the profile was not applied, or the child did not start.
		return fmt.Sprintf("%v: %s", err, strings.Join(strings.Fields(string(raw)), " ")), false
	}
}

// closedProfile is the profile a closed session gets, with what the test binary
// needs to start.
func closedProfile(t *testing.T) string {
	t.Helper()
	dir := ResolvePath(t.TempDir())
	plan := &Plan{Network: fleet.SandboxNetworkClosed, Write: []string{dir},
		Read: append([]string{dir, filepath.Dir(self(t))}, SystemReadRoots...)}
	p, err := plan.Profile()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestClosedLoopbackCandidates is the measurement behind muster #952, not a
// check: it tries every rule that might refuse this machine's own addresses and
// logs what each one reaches.
func TestClosedLoopbackCandidates(t *testing.T) {
	if os.Getenv("MUSTER_SBPL_MEASURE") != "1" {
		t.Skip("a measurement: set MUSTER_SBPL_MEASURE=1")
	}
	needLabel(t)
	targets := netTargets(t)
	ownV4 := ""
	for _, to := range targets {
		if to.label == "own-v4-1" {
			ownV4 = to.ip
		}
	}
	if ownV4 == "" {
		t.Fatal("this machine has no address but loopback")
	}
	redact := strings.NewReplacer(ownV4, "<own-v4-1>")

	const current = "(allow network-outbound (remote ip \"localhost:*\"))\n"
	profile := closedProfile(t)
	if n := strings.Count(profile, current); n != 1 {
		t.Fatalf("the rule to replace occurs %d times in\n%s", n, profile)
	}
	type candidate struct{ name, profile string }
	candidates := []candidate{
		{"deny-all", strings.Replace(profile, current, "", 1)},
		{"C0", profile},
	}
	// The newer profile dialects reject a filter the profile uses elsewhere, so
	// the address filter is asked on its own.
	for _, version := range []string{"1", "2", "3"} {
		for name, host := range map[string]string{"localhost": "localhost:*", "v4": "127.0.0.1:*", "v6": "::1:*"} {
			candidates = append(candidates, candidate{"minimal-v" + version + "-" + name,
				"(version " + version + ")\n(allow default)\n(deny network-outbound)\n(allow network-outbound (remote ip \"" + host + "\"))\n"})
		}
	}

	line := func(name string, run func(netTarget) (string, bool)) map[string]string {
		got := map[string]string{}
		parts := []string{name}
		for _, to := range targets {
			r, reported := run(to)
			if !reported {
				t.Log(name + " not applied: " + redact.Replace(r))
				return nil
			}
			got[to.label] = r
			parts = append(parts, to.label+"="+r)
		}
		t.Log(strings.Join(parts, " "))
		return got
	}

	control := line("unconfined", dialer(t, ""))
	for _, to := range targets {
		if control[to.label] != "connected" {
			t.Logf("VOID column %s: unconfined it answered %q", to.label, control[to.label])
		}
	}
	if control["loop-v4"] != "connected" || control["own-v4-1"] != "connected" {
		t.Fatal("the control failed, so nothing below would mean anything")
	}
	// An address nothing reaches even unconfined costs a timeout per candidate.
	targets = slices.DeleteFunc(targets, func(to netTarget) bool { return control[to.label] != "connected" })
	for _, c := range candidates {
		got := line(c.name, dialer(t, c.profile))
		if c.name == "deny-all" {
			for _, to := range targets {
				if got[to.label] != "EPERM" {
					t.Errorf("deny-all: %s answered %q, so the probe cannot see a refusal there", to.label, got[to.label])
				}
			}
		}
	}
}

// TestClosedInbound is the other half of the measurement (muster #952): whether
// a listener inside a closed session is reached on this machine's own address.
// The rule looks at the listener's address only, so a caller on this machine
// asks the same question as one elsewhere.
func TestClosedInbound(t *testing.T) {
	if os.Getenv("MUSTER_SBPL_MEASURE") != "1" {
		t.Skip("a measurement: set MUSTER_SBPL_MEASURE=1")
	}
	needLabel(t)
	ownV4 := ""
	for _, to := range netTargets(t) {
		if to.label == "own-v4-1" {
			ownV4 = to.ip
		}
	}
	if ownV4 == "" {
		t.Fatal("this machine has no address but loopback")
	}
	profile := closedProfile(t)
	const inbound = "(allow network-inbound (local ip \"localhost:*\"))\n"
	if n := strings.Count(profile, inbound); n != 1 {
		t.Fatalf("the inbound rule occurs %d times in\n%s", n, profile)
	}
	ask := func(profile, bind, dial string) string {
		argv := []string{self(t), "__listen", net.JoinHostPort(bind, "0")}
		if profile != "" {
			file := filepath.Join(t.TempDir(), "profile.sb")
			if err := os.WriteFile(file, []byte(profile), 0o600); err != nil {
				t.Fatal(err)
			}
			argv = append([]string{"/usr/bin/sandbox-exec", "-f", file}, argv...)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		lines := bufio.NewScanner(out)
		var said []string
		caller := "not asked"
		if lines.Scan() {
			said = append(said, lines.Text())
			if port, ok := strings.CutPrefix(lines.Text(), "port="); ok {
				caller = "not served"
				if c, err := net.DialTimeout("tcp4", net.JoinHostPort(dial, port), 3*time.Second); err == nil {
					_ = c.SetDeadline(time.Now().Add(3 * time.Second))
					got := make([]byte, 2)
					if _, err := io.ReadFull(c, got); err == nil && string(got) == "hi" {
						caller = "served"
					}
					_ = c.Close()
				}
			}
		}
		for lines.Scan() {
			said = append(said, lines.Text())
		}
		_ = cmd.Wait()
		return "caller " + caller + "; listener " + strings.Join(said, " ")
	}
	for _, p := range []struct{ name, profile string }{
		{"unconfined", ""},
		{"closed", profile},
		{"closed-no-inbound-allow", strings.Replace(profile, inbound, "", 1)},
	} {
		for _, c := range []struct{ name, bind, dial string }{
			{"bind-loopback dial-loopback", "127.0.0.1", "127.0.0.1"},
			{"bind-own dial-own", ownV4, ownV4},
			{"bind-any dial-own", "0.0.0.0", ownV4},
		} {
			t.Logf("inbound %s %s: %s", p.name, c.name, ask(p.profile, c.bind, c.dial))
		}
	}
}
