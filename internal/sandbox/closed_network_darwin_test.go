package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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
	var ownV4, port string
	for _, to := range targets {
		if to.label == "loop-v4" {
			port = to.port
		}
		if to.label == "own-v4-1" {
			ownV4 = to.ip
		}
	}
	if ownV4 == "" {
		t.Fatal("this machine has no address but loopback")
	}
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	redact := strings.NewReplacer(ownV4, "<own-v4-1>", hostname, "<hostname>")

	const current = "(allow network-outbound (remote ip \"localhost:*\"))\n"
	profile := closedProfile(t)
	if n := strings.Count(profile, current); n != 1 {
		t.Fatalf("the rule to replace occurs %d times in\n%s", n, profile)
	}
	allow := func(filter string) string { return "(allow network-outbound " + filter + ")" }
	remote := func(proto, host string) string { return "(remote " + proto + " \"" + host + "\")" }
	c0 := allow(remote("ip", "localhost:*"))
	type candidate struct{ name, version, rule string }
	candidates := []candidate{
		{"deny-all", "", ""},
		{"made-up-filter", "", allow(`(remote no-such-filter "x")`)},
		{"C0", "", c0},
	}
	one := func(name, version, rule string) {
		candidates = append(candidates, candidate{name, version, rule})
	}
	for _, proto := range []string{"ip", "ip4"} {
		one("C1-"+proto+"-127.0.0.1", "", allow(remote(proto, "127.0.0.1:*")))
		one("C1-"+proto+"-127/8", "", allow(remote(proto, "127.0.0.0/8:*")))
	}
	for _, proto := range []string{"ip", "ip6"} {
		one("C1-"+proto+"-::1", "", allow(remote(proto, "::1:*")))
		one("C1-"+proto+"-[::1]", "", allow(remote(proto, "[::1]:*")))
	}
	one("C2-v2-numeric", "2", allow(remote("ip", "127.0.0.1:*")))
	one("C2-v3-numeric", "3", allow(remote("ip", "127.0.0.1:*")))
	one("C2-v3-localhost", "3", c0)
	for _, proto := range []string{"ip4", "tcp", "tcp4", "ip6", "tcp6"} {
		one("C3-"+proto+"-localhost", "", allow(remote(proto, "localhost:*")))
	}
	one("C4-ip4+ip6", "", allow(remote("ip4", "localhost:*")+" "+remote("ip6", "localhost:*")))
	one("C5-local", "", allow(`(local ip "localhost:*")`))
	one("C5-local-and-remote", "", allow(`(require-all (local ip "localhost:*") (remote ip "localhost:*"))`))
	one("C6-deny-own", "", c0+"\n(deny network-outbound "+remote("ip", ownV4+":*")+")")
	one("C6-deny-hostname", "", c0+"\n(deny network-outbound "+remote("ip", hostname+":*")+")")
	one("C7-not-own", "", allow(`(require-all (remote ip "localhost:*") (require-not (remote ip "`+ownV4+`:*")))`))
	one("C7-not-local", "", allow(`(require-all (remote ip "localhost:*") (require-not (local ip "localhost:*")))`))
	one("C7-ip-not-ip4", "", allow(`(require-all (remote ip "localhost:*") (require-not (remote ip4 "localhost:*")))`))
	one("C8-interface", "", allow(`(interface "lo0")`))
	one("C8-network-interface", "", allow(`(network-interface "lo0")`))
	one("C8-remote-interface", "", allow(`(remote interface "lo0")`))
	one("C9-regex", "", allow(`(remote ip (regex #"^127\."))`))
	one("C9-prefix", "", allow(`(remote ip (prefix "127."))`))
	one("C10-one-port", "", allow(remote("ip", "localhost:"+port)))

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
	for _, c := range candidates {
		p := strings.Replace(profile, current, c.rule+"\n", 1)
		if c.version != "" {
			p = strings.Replace(p, "(version 1)\n", "(version "+c.version+")\n", 1)
		}
		t.Log(c.name + " rule: " + redact.Replace(strings.ReplaceAll(c.rule, "\n", " ")))
		got := line(c.name, dialer(t, p))
		if c.name == "deny-all" {
			for _, to := range targets {
				if got[to.label] != "EPERM" {
					t.Errorf("deny-all: %s answered %q, so the probe cannot see a refusal there", to.label, got[to.label])
				}
			}
		}
	}
}
