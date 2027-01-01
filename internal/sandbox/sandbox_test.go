package sandbox

import (
	"os"
	"runtime"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

func TestProfileDeniesTheThreeClassesAndGrantsOnlyWhatItIsGiven(t *testing.T) {
	p, err := (&Plan{Read: []string{"/usr", "/work"}, Write: []string{"/work"}}).Profile()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"(deny file-read* file-write*)",
		"(deny network-outbound (remote unix-socket))",
		"(deny mach-lookup)",
		`(subpath "/work")`,
		`(allow network-outbound (literal "` + ResolverSocket + `"))`,
		"(deny signal)",
		"(allow signal (target same-sandbox))",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("profile lacks %q:\n%s", want, p)
		}
	}
	// The keychain's services are the most valuable thing a mach lookup reaches
	// on a user's machine; they must never ride in on the shared allow-list.
	for _, n := range MachAllow {
		if strings.Contains(n, "SecurityServer") || strings.Contains(n, "securityd") || strings.Contains(n, "secd") {
			t.Errorf("machAllow carries a keychain service: %s", n)
		}
	}
}

func TestProfileClosedNetworkIsLoopbackOnlyAndDropsTheResolver(t *testing.T) {
	p, err := (&Plan{Network: fleet.SandboxNetworkClosed, Read: []string{"/usr"}}).Profile()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(p, ResolverSocket) {
		t.Errorf("closed network still allows the resolver:\n%s", p)
	}
	if !strings.Contains(p, `(allow network-outbound (remote ip "localhost:*"))`) {
		t.Errorf("closed network lacks loopback:\n%s", p)
	}
}

// muster #1054: a confined process cannot signal one outside its sandbox, on either
// network posture, and does keep the right to signal its own children.
func TestProfileDeniesSignalOutsideTheSandboxOnBothPostures(t *testing.T) {
	for _, network := range []fleet.SandboxNetwork{fleet.SandboxNetworkOpen, fleet.SandboxNetworkClosed} {
		p, err := (&Plan{Network: network, Read: []string{"/usr"}}).Profile()
		if err != nil {
			t.Fatal(err)
		}
		deny := strings.Index(p, "(deny signal)\n")
		allow := strings.Index(p, "(allow signal (target same-sandbox))\n")
		if deny < 0 || allow < 0 {
			t.Errorf("the %s profile lacks the signal rules:\n%s", network, p)
			continue
		}
		if allow < deny {
			t.Errorf("the %s profile allows signal before denying it, so the deny wins:\n%s", network, p)
		}
		if strings.Index(p, "(allow default)") > deny {
			t.Errorf("the %s profile denies signal before its catch-all allow:\n%s", network, p)
		}
	}
}

func TestProfileRefusesAPathItCannotQuote(t *testing.T) {
	if _, err := (&Plan{Read: []string{"/a\nb"}}).Profile(); err == nil {
		t.Fatal("a path with a control character was rendered into a profile")
	}
}

func TestStateReportsWhatIsInForceDefaultsIncluded(t *testing.T) {
	st := (&Plan{Read: []string{"/usr", "/w"}, Write: []string{"/w"}}).State()
	if st.Network != fleet.SandboxNetworkOpen {
		t.Errorf("network = %q, want the default %q", st.Network, fleet.SandboxNetworkOpen)
	}
	if st.Mechanism != Mechanism || len(st.Denies) != 3 {
		t.Errorf("state = %+v", st)
	}
	if len(st.ReadPaths) != 2 || len(st.WritePaths) != 1 {
		t.Errorf("paths = %v / %v", st.ReadPaths, st.WritePaths)
	}
}

func TestInstallRootsNeverOpensTheHome(t *testing.T) {
	got := InstallRoots("/opt/x/bin/agent", "/opt/x")
	if len(got) != 1 {
		t.Fatalf("a layout whose prefix is the home was opened: %v", got)
	}
	got = InstallRoots("/opt/x/bin/agent", "/home/u")
	if len(got) != 2 || got[1] != "/opt/x" {
		t.Fatalf("conventional <prefix>/bin layout: %v", got)
	}
}

func TestCoversOrIsAndDedupe(t *testing.T) {
	if !CoversOrIs("/a", "/a") || !CoversOrIs("/a", "/a/b") || CoversOrIs("/a", "/ab") {
		t.Error("CoversOrIs is wrong about prefixes")
	}
	if got := Dedupe([]string{"/b", "/a", "/b"}); len(got) != 2 || got[0] != "/a" {
		t.Errorf("Dedupe = %v", got)
	}
}

func TestHostSupportIsDeclaredOnlyWhereItCanBeEnforced(t *testing.T) {
	sup, why := HostSupport()
	switch runtime.GOOS {
	case "darwin":
		if sup == nil {
			t.Skipf("macOS host that cannot apply a profile (nested sandbox?): %s", why)
		}
		if len(sup.Denies) != 3 {
			t.Fatalf("a host support that does not deny every class: %+v", sup)
		}
		if sup.Mechanism != Mechanism {
			t.Fatalf("mechanism = %q, want %q", sup.Mechanism, Mechanism)
		}
	case "linux":
		// Whether a Linux host offers the mechanism depends on its kernel and on the
		// launcher being named, which this test binary does not do; the answer must be
		// one or the other, never a declaration without all three denies, and never a
		// refusal without a reason that names the mechanism.
		if sup == nil {
			if !strings.HasPrefix(why, MechanismLinux+": ") {
				t.Fatalf("a Linux refusal that does not name its mechanism: %q", why)
			}
			return
		}
		if len(sup.Denies) != 3 || sup.Mechanism != MechanismLinux {
			t.Fatalf("a host support that does not deny every class: %+v", sup)
		}
	default:
		if sup != nil || why == "" {
			t.Fatalf("declared a sandbox on %s, or gave no reason: %+v %q", runtime.GOOS, sup, why)
		}
	}
}

// The rules of a session whose end has to be shown are its alone: every other caller
// gets the shared profile without them (testdata).
func TestProfile_WithoutASessionIsUnchanged(t *testing.T) {
	for _, network := range []fleet.SandboxNetwork{fleet.SandboxNetworkOpen, fleet.SandboxNetworkClosed} {
		plan := &Plan{Network: network, Read: []string{"/usr", "/work"}, Write: []string{"/work"}}
		got, err := plan.Profile()
		if err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile("testdata/profile-" + string(network) + ".sb")
		if err != nil {
			t.Fatal(err)
		}
		if got != strings.ReplaceAll(string(want), "\r\n", "\n") {
			t.Errorf("the profile with a network that is %s is now\n%s", network, got)
		}

		plan.Session = &SessionRules{Label: NewLabel(), PreferenceDomain: "com.example.own"}
		with, err := plan.Profile()
		if err != nil {
			t.Fatal(err)
		}
		more, isAfter := strings.CutPrefix(with, got)
		if !isAfter {
			t.Fatalf("a session's rules do not come last:\n%s", with)
		}
		for _, rule := range []string{plan.Session.Label, `(allow mach-lookup (global-name "com.apple.cfprefsd.agent"))`,
			`(deny user-preference-read user-preference-write)`, `(preference-domain "com.example.own")`,
			"(deny process-info*)", `(deny sysctl-read (sysctl-name-prefix "kern.procargs"))`} {
			if !strings.Contains(more, rule) {
				t.Errorf("a session's rules lack %s:\n%s", rule, more)
			}
		}
		plan.Session.Label = `x") (allow default) ("`
		if _, err := plan.Profile(); err == nil {
			t.Error("a label that is none is written into a profile")
		}
	}
}
