//go:build !windows

package codex

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// finish waits for an attempt to end.
func finish(t *testing.T, d *Driver, id string) fleet.CredentialLogin {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		l, err := d.AccountLoginStatus(id)
		must(t, err)
		if l.State != fleet.LoginPending && l.State != fleet.LoginProving {
			return l
		}
	}
	t.Fatal("the attempt never ended")
	return fleet.CredentialLogin{}
}

// addAccount signs address in and returns the account's id.
func addAccount(t *testing.T, r *rig, d *Driver, address string) string {
	t.Helper()
	l, err := d.StartAccountLogin(nil)
	must(t, err)
	r.act(actApprove + address)
	l = finish(t, d, l.ID)
	if l.State != fleet.LoginApproved {
		t.Fatalf("sign-in ended %s: %s", l.State, l.Reason)
	}
	return l.AccountID
}

func kindOf(err error) (fleet.ErrorKind, string, bool) {
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		return "", "", false
	}
	return fe.Kind, fe.Reason, fe.Retryable
}

// noServersLeft fails when a server the stand-in recorded still runs.
func noServersLeft(t *testing.T, r *rig) {
	t.Helper()
	for _, s := range r.starts() {
		if err := syscall.Kill(s.Pid, 0); err == nil {
			t.Errorf("server %d still runs", s.Pid)
		}
	}
}

func TestSignIn_SeatIsEmptyClosedAndServerIsGone(t *testing.T) {
	r := newRig(t)
	r.script(script{AccountFails: 2}) // "not known" is asked again, never read as "nobody"
	d := r.driver(quick())
	addAccount(t, r, d, "one@example.test")

	doc := d.seats.view()
	if len(doc.Seats) != 1 || doc.Seats[0].State != seatFree || doc.Seats[0].Holder != "" {
		t.Fatalf("register: %+v", doc.Seats)
	}
	dir := d.seats.seatDir(doc.Seats[0].ID)
	var left []string
	must(t, filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		must(t, err)
		fi, err := e.Info()
		must(t, err)
		if fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is open to others: %v", e.Name(), fi.Mode())
		}
		rel, _ := filepath.Rel(dir, p)
		left = append(left, rel)
		return nil
	}))
	if want := []string{".", codexName, codexName + "/" + signInName, homeName, tmpName}; !slices.Equal(left, want) {
		t.Errorf("the seat holds %v, want %v", left, want)
	}
	noServersLeft(t, r)

	s := r.starts()[0]
	if !slices.Equal(s.Args, []string{"--listen", "stdio://"}) {
		t.Errorf("arguments: %v", s.Args)
	}
	for _, want := range []string{`cli_auth_credentials_store = "file"`, "check_for_update_on_startup = false", "plugins = false", "apps = false"} {
		if !strings.Contains(s.Settings, want) {
			t.Errorf("the settings lack %s", want)
		}
	}
}

func TestSignIn_ServerGetsABuiltEnvironment(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "not-for-the-server")
	t.Setenv("CODEX_HOME", "/a/persons/own")
	t.Setenv("FLEET_TOKEN", "not-for-the-server")
	r := newRig(t)
	d := r.driver(quick())
	addAccount(t, r, d, "one@example.test")
	dir := d.seats.seatDir(d.seats.view().Seats[0].ID)
	for _, kv := range r.starts()[0].Env {
		k, v, _ := strings.Cut(kv, "=")
		want := map[string]string{"HOME": filepath.Join(dir, homeName), "CODEX_HOME": filepath.Join(dir, codexName),
			"TMPDIR": filepath.Join(dir, tmpName), "PATH": v, "LANG": os.Getenv("LANG")}
		if got, ok := want[k]; !ok || got != v {
			t.Errorf("the server was given %s", k)
		}
	}
}

// Every way an attempt ends without an account leaves no seat, no account and no
// server, and says nothing the server said.
func TestSignIn_EveryOtherEndLeavesNothing(t *testing.T) {
	short := quick()
	short.lifetime, short.grace = 50*time.Millisecond, 50*time.Millisecond
	impatient := quick()
	impatient.name = 200 * time.Millisecond
	kill := quick()
	kill.stop = 50 * time.Millisecond
	for name, tc := range map[string]struct {
		script script
		limits limits
		act    string
		state  fleet.CredentialLoginState
		reason string
	}{
		"refused":                 {act: actDeny, limits: quick(), state: fleet.LoginFailed, reason: "device-code sign-in"},
		"the server times it out": {act: actTimeout, limits: quick(), state: fleet.LoginExpired, reason: "device-code sign-in"},
		"nobody answers":          {limits: short, state: fleet.LoginExpired, reason: "device-code sign-in"},
		"the server dies":         {act: actExit, limits: quick(), state: fleet.LoginFailed, reason: "stopped"},
		"a server that stays":     {act: actDeny, script: script{Stubborn: true}, limits: kill, state: fleet.LoginFailed},
		"no account named":        {act: actApprove, script: script{Account: "null"}, limits: quick(), state: fleet.LoginFailed, reason: "no account"},
		"not a plan":              {act: actApprove, script: script{Account: `{"type":"apiKey"}`}, limits: quick(), state: fleet.LoginFailed, reason: "not a ChatGPT plan"},
		"no address":              {act: actApprove, script: script{Account: `{"type":"chatgpt","email":null,"planType":"pro"}`}, limits: quick(), state: fleet.LoginFailed, reason: "no address"},
		"never named":             {act: actApprove, script: script{AccountFails: 1 << 30}, limits: impatient, state: fleet.LoginFailed, reason: "could not say"},
		"nothing stored":          {act: actApprove + "a@example.test", script: script{NoFile: true}, limits: quick(), state: fleet.LoginFailed, reason: "not stored"},
		"stored for all to read":  {act: actApprove + "a@example.test", script: script{FileMode: 0o644}, limits: quick(), state: fleet.LoginFailed, reason: "not stored"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.script(tc.script)
			d := r.driver(tc.limits)
			l, err := d.StartAccountLogin(func(string) { t.Error("an account was reported as added") })
			must(t, err)
			if tc.act != "" {
				r.act(tc.act)
			}
			l = finish(t, d, l.ID)
			if l.State != tc.state || l.Reason == "" || !strings.Contains(l.Reason, tc.reason) || l.Code != "" || l.URL != "" {
				t.Errorf("ended %+v", l)
			}
			if all := l.Reason + r.logged(); strings.Contains(all, "auth.example.test") || strings.Contains(all, "a@example.test") || strings.Contains(all, r.state) {
				t.Errorf("an address or a path got out: %s", all)
			}
			if f := r.folders(); len(f) != 0 {
				t.Errorf("seat folders left: %v", f)
			}
			if doc := d.seats.view(); len(doc.Seats)+len(doc.Accounts) != 0 {
				t.Errorf("registered: %+v", doc)
			}
			noServersLeft(t, r)
			// And the next one works.
			r.script(script{})
			addAccount(t, r, d, "next@example.test")
		})
	}
}

func TestSignIn_OneThatCannotStartLeavesNothing(t *testing.T) {
	hurry := quick()
	hurry.start = 2 * time.Second // the sign-in after it has the same bound
	for name, tc := range map[string]struct {
		script script
		limits limits
		kind   fleet.ErrorKind
		say    string
	}{
		"no code":       {script{NoCode: true}, quick(), fleet.ErrorUnreachable, "sign-in code"},
		"no answer":     {script{Mute: true}, hurry, fleet.ErrorUnreachable, "in time"},
		"wrong version": {script{Version: "0.181.0"}, quick(), fleet.ErrorUnsupported, PinnedVersion},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.script(tc.script)
			d := r.driver(tc.limits)
			_, err := d.StartAccountLogin(nil)
			if kind, _, _ := kindOf(err); kind != tc.kind || !strings.Contains(err.Error(), tc.say) || strings.Contains(err.Error(), "example.test") {
				t.Errorf("got %v", err)
			}
			if f := r.folders(); len(f) != 0 {
				t.Errorf("seat folders left: %v", f)
			}
			noServersLeft(t, r)
			r.script(script{})
			addAccount(t, r, d, "next@example.test")
		})
	}
}

func TestSignIn_AStoppedServiceLeavesNothingAndTakesNoMore(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	_, err := d.StartAccountLogin(nil)
	must(t, err)
	must(t, d.Shutdown())
	if f := r.folders(); len(f) != 0 {
		t.Errorf("seat folders left: %v", f)
	}
	noServersLeft(t, r)
	if _, err := d.StartAccountLogin(nil); err == nil {
		t.Error("a stopped driver started a sign-in")
	}
}

func TestSignIn_TwoRequestsAtOnceAreOneAttempt(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	got := make(chan fleet.CredentialLogin, 4)
	for range cap(got) {
		go func() {
			l, err := d.StartAccountLogin(nil)
			if err != nil {
				t.Error(err)
			}
			got <- l
		}()
	}
	first := <-got
	for range cap(got) - 1 {
		if l := <-got; l.ID != first.ID || l.Code != testCode {
			t.Errorf("another attempt: %+v", l)
		}
	}
	if n := len(r.starts()); n != 1 {
		t.Errorf("%d servers started", n)
	}
}

func TestSignIn_NoCodeIsTakenBack(t *testing.T) {
	r := newRig(t)
	d := r.driver(quick())
	l, err := d.StartAccountLogin(nil)
	must(t, err)
	code := []byte("1234")
	_, err = d.SubmitAccountLoginCode(l.ID, code)
	if kind, _, _ := kindOf(err); kind != fleet.ErrorConflict || strings.Trim(string(code), "\x00") != "" {
		t.Errorf("got %v, code %q", err, code)
	}
	for _, f := range []func() error{
		func() error { _, err := d.SubmitAccountLoginCode("another", nil); return err },
		func() error { _, err := d.AccountLoginStatus("another"); return err },
	} {
		if kind, _, _ := kindOf(f()); kind != fleet.ErrorNotFound {
			t.Error("an unknown attempt was found")
		}
	}
}

func TestCheckPackage(t *testing.T) {
	for name, tc := range map[string]struct {
		break_ func(*testing.T, *rig)
		cause  fleet.UnavailableCause
	}{
		"nothing there":         {func(t *testing.T, r *rig) { must(t, os.Remove(filepath.Join(r.pkg, manifestName))) }, fleet.CauseNotInstalled},
		"another version":       {func(t *testing.T, r *rig) { r.manifest("0.181.0") }, fleet.CauseUnsupportedVersion},
		"no version":            {func(t *testing.T, r *rig) { r.manifest("") }, fleet.CauseStartFailed},
		"no helper":             {func(t *testing.T, r *rig) { must(t, os.Remove(filepath.Join(r.pkg, helperPrograms[0]))) }, fleet.CauseNotInstalled},
		"helper not executable": {func(t *testing.T, r *rig) { must(t, os.Chmod(filepath.Join(r.pkg, helperPrograms[1]), 0o644)) }, fleet.CauseNotExecutable},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			if f := CheckPackage(r.pkg); f != nil {
				t.Fatalf("a whole package: %+v", f)
			}
			d := r.driver(quick())
			tc.break_(t, r)
			f := CheckPackage(r.pkg)
			if f == nil || f.Cause != tc.cause || strings.Contains(f.Problem, r.pkg) {
				t.Fatalf("got %+v, want %s", f, tc.cause)
			}
			// Under a running service it is seen, and nothing is started on it.
			if cause, _, refused := d.RuntimeRefusal(t.Context()); !refused || cause != tc.cause {
				t.Errorf("the row says %s", cause)
			}
			if _, err := d.StartAccountLogin(nil); err == nil || len(r.starts()) != 0 {
				t.Errorf("a sign-in was started on it: %v", err)
			}
			if _, err := New(r.config(quick())); err == nil {
				t.Error("the driver started on it")
			}
		})
	}
}
