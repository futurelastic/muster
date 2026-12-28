package tmux

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #853: where the runtime keeps its sign-in in a file, the machine's own
// credential generation is that file's time. The state file is rewritten in
// ordinary use and says nothing about a sign-in.

// machineSignIn is the machine's own two files, with a session on its sign-in.
type machineSignIn struct {
	e                *sandboxEnv
	state, signInTo  string
	stateAt, firstAt time.Time
}

func newMachineSignIn(t *testing.T) *machineSignIn {
	t.Helper()
	e, _, _ := accountListEnv(t)
	e.d.signInInFile = true
	m := &machineSignIn{e: e,
		state:    filepath.Join(e.home, ".claude.json"),
		signInTo: filepath.Join(e.d.accounts.ConfigDir(), ".credentials.json"),
		firstAt:  time.Unix(1785100000, 0),
		stateAt:  time.Unix(1785200000, 0),
	}
	m.signIn(t, m.firstAt)
	m.touch(t, m.state, m.stateAt)
	return m
}

func (m *machineSignIn) touch(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func (m *machineSignIn) signIn(t *testing.T, at time.Time) {
	t.Helper()
	if err := os.WriteFile(m.signInTo, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m.touch(t, m.signInTo, at)
}

func TestTheMachinesGenerationMovesOnASignInNotOnAStateWrite(t *testing.T) {
	m := newMachineSignIn(t)
	startOn(t, m.e, "on-primary", nil)
	check := func(when string, want time.Time) {
		t.Helper()
		wantGeneration(t, when+": machine", m.e.d.credentialGeneration(), want)
		wantGeneration(t, when+": session", sessionGenerationsOf(t, m.e)["on-primary"], want)
	}
	check("signed in", m.firstAt)

	m.touch(t, m.state, m.stateAt.Add(time.Hour))
	check("after an ordinary state write", m.firstAt)

	again := m.firstAt.Add(48 * time.Hour)
	m.signIn(t, again)
	check("after a new sign-in", again)

	// No sign-in file: nobody can tell, and the state file is not asked instead.
	if err := os.Remove(m.signInTo); err != nil {
		t.Fatal(err)
	}
	check("signed out", time.Time{})

	// Where the sign-in may be in the system's own store, the state file is all
	// there is.
	m.e.d.signInInFile = false
	check("no sign-in file on this platform", m.stateAt.Add(time.Hour))
}

// A credential path that is not the default folder's state file is the
// operator's own choice (FLEET_CREDENTIAL_PATH), and is stat'ed as it is.
func TestANamedCredentialFileIsStillTheMachinesGeneration(t *testing.T) {
	m := newMachineSignIn(t)
	named := filepath.Join(m.e.home, "named-credential")
	if err := os.WriteFile(named, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1785300000, 0)
	m.touch(t, named, at)
	m.e.d.credentialPath = named
	wantGeneration(t, "named file", m.e.d.credentialGeneration(), at)
}

// A refused block on the machine's own sign-in ends on a new sign-in and a
// served turn: not on a state write, and also when no sign-in file was there
// when the block began.
func TestARefusedMachineSignInEndsOnItsSignInFile(t *testing.T) {
	for name, signedOutFirst := range map[string]bool{"signed in": false, "signed out": true} {
		t.Run(name, func(t *testing.T) {
			m := newMachineSignIn(t)
			if signedOutFirst {
				if err := os.Remove(m.signInTo); err != nil {
					t.Fatal(err)
				}
			}
			r := &refusedFolder{e: m.e}
			startOn(t, m.e, "on-screen", nil)
			startOn(t, m.e, "beside", nil)
			m.e.f.setCapture("%on-screen", fixtureSignInRequired)
			// The block itself: while no sign-in file is there, the account list
			// reads signed out whatever the block says.
			blocked := func(beside string) bool {
				t.Helper()
				r.read(t, beside)
				q, _ := m.e.d.quotaBlockFor(credentialDefault)
				return q != nil && q.Cause == fleet.QuotaCauseCredentialRefused
			}
			if !blocked(idleFixtureFor("beside")) {
				t.Fatal("no refused block for a session on the sign-in screen")
			}
			m.touch(t, m.state, m.stateAt.Add(time.Hour))
			if !blocked(workingFixture) {
				t.Fatal("an ordinary state write ended the block")
			}
			m.signIn(t, m.firstAt.Add(48*time.Hour))
			if blocked(workingFixture) {
				t.Error("signed in again and served, but the block stands")
			}
		})
	}
}
