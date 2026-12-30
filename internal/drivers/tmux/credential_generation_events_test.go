package tmux

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #1017: a state-file write must not announce every session or the
// machine's account, while a real sign-in file still announces both. The
// generation value itself still rides on events that do fire.

func credentialSubDriver(t *testing.T, f *fakeMux, r *ctlRegistry, signInInFile bool) (d *Driver, statePath, signInPath string) {
	t.Helper()
	base := t.TempDir()
	cfg := filepath.Join(base, ".claude")
	if err := os.MkdirAll(filepath.Join(cfg, agentProjectsDir), 0o700); err != nil {
		t.Fatal(err)
	}
	statePath = filepath.Join(base, ".claude.json")
	signInPath = filepath.Join(cfg, ".credentials.json")
	if err := os.WriteFile(statePath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d = New("testbox",
		withExec(f.exec),
		withCtlDialer(r.dial),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		WithRecordRoot(filepath.Join(cfg, agentProjectsDir)),
		WithAccountFolders(AccountFolderOptions{Root: filepath.Join(base, "accounts")}),
		WithCredentialPath(statePath),
	)
	d.signInInFile = signInInFile
	return d, statePath, signInPath
}

func writeCredentialFile(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func awaitSessionState(t *testing.T, s driver.EventStream, id string, status fleet.Status) fleet.SessionStatePayload {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		ev, ok := nextWithin(t, s, time.Until(deadline))
		if !ok {
			t.Fatalf("no %s event for %s", fleet.EventSessionState, id)
		}
		if ev.Kind == fleet.EventMachineAccount {
			t.Fatalf("unexpected machine.account while waiting for session.state for %s", id)
		}
		if ev.Kind != fleet.EventSessionState {
			t.Fatalf("unexpected event %q while waiting for session.state for %s", ev.Kind, id)
		}
		p, ok := ev.Payload.(fleet.SessionStatePayload)
		if !ok {
			t.Fatalf("payload type %T, want SessionStatePayload", ev.Payload)
		}
		if p.Ref.ID == id && p.State.Status == status {
			return p
		}
	}
	t.Fatalf("no session.state %s -> %q", id, status)
	return fleet.SessionStatePayload{}
}

func assertCredentialFileWriteAnnouncesNoSessionsAndNoMachineAccount(t *testing.T, f *fakeMux, r *ctlRegistry, d *Driver, path, what string) {
	t.Helper()
	baseline := time.Unix(1785600500, 0)
	if err := os.Chtimes(path, baseline, baseline); err != nil {
		t.Fatal(err)
	}

	s, err := d.Subscribe(context.Background(), testCaller, driver.SubscribeFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Seed the credential comparison and prove the stream is fully running
	// before touching the credential file.
	f.setCapture("%1", fixtureWorking)
	fire(r.contentFor("alpha💬"), "output")
	awaitSessionState(t, s, "alpha💬", fleet.StatusWorking)

	rotated := baseline.Add(time.Hour)
	if err := os.Chtimes(path, rotated, rotated); err != nil {
		t.Fatal(err)
	}

	// A normal event in the same pass must still carry the new generation, while
	// the credential change alone adds no machine.account and no beta state.
	f.setCapture("%1", fixtureUnsent)
	fire(r.contentFor("alpha💬"), "output")
	alpha := awaitSessionState(t, s, "alpha💬", fleet.StatusWaitingInput)
	if alpha.State.CredentialGeneration == nil || !alpha.State.CredentialGeneration.Equal(rotated) {
		t.Errorf("alpha generation = %v, want %v (the field must travel on a real event)", alpha.State.CredentialGeneration, rotated)
	}

	// Bound the pass with a later real change on beta; any credential-only beta
	// event from the earlier pass arrives before this sentinel and is caught by
	// its unchanged status.
	f.setCapture("%2", fixtureWorking)
	fire(r.contentFor("beta"), "output")
	deadline := time.Now().Add(4 * time.Second)
	for {
		ev, ok := nextWithin(t, s, time.Until(deadline))
		if !ok {
			t.Fatal("no sentinel session.state for beta")
		}
		if ev.Kind == fleet.EventMachineAccount {
			t.Fatalf("machine.account fired on an ordinary %s write", what)
		}
		if ev.Kind != fleet.EventSessionState {
			t.Fatalf("unexpected event %q", ev.Kind)
		}
		p, ok := ev.Payload.(fleet.SessionStatePayload)
		if !ok {
			t.Fatalf("payload type %T, want SessionStatePayload", ev.Payload)
		}
		if p.Ref.ID != "beta" {
			t.Fatalf("unexpected session.state for %s after the %s write", p.Ref.ID, what)
		}
		if p.State.Status != fleet.StatusWorking {
			t.Fatalf("beta was announced with unchanged status %q (credential-only event)", p.State.Status)
		}
		if p.State.CredentialGeneration == nil || !p.State.CredentialGeneration.Equal(rotated) {
			t.Errorf("beta generation = %v, want %v on its real event", p.State.CredentialGeneration, rotated)
		}
		break
	}
}

func TestAStateFileWriteAnnouncesNoSessionsAndNoMachineAccount(t *testing.T) {
	f := twoSessions()
	r := &ctlRegistry{}
	d, statePath, _ := credentialSubDriver(t, f, r, false)
	assertCredentialFileWriteAnnouncesNoSessionsAndNoMachineAccount(t, f, r, d, statePath, "state-file")
}

// muster #1018: a credential path that names another file the operator chose
// is still read as it is and not treated as a sign-in file.
func TestANamedCredentialFileThatIsNotTheDefaultSignInFileAnnouncesNothing(t *testing.T) {
	for _, tc := range []struct {
		name         string
		signInInFile bool
	}{
		{"sign-in in file", true},
		{"no sign-in file", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := twoSessions()
			r := &ctlRegistry{}
			d, statePath, _ := credentialSubDriver(t, f, r, tc.signInInFile)
			named := filepath.Join(filepath.Dir(statePath), "named-credentials")
			writeCredentialFile(t, named, time.Unix(1785600000, 0))
			d.credentialPath = named
			assertCredentialFileWriteAnnouncesNoSessionsAndNoMachineAccount(t, f, r, d, named, "named credential-file")
		})
	}
}

func assertSignInFileWriteAnnouncesMachineAccountAndSessions(t *testing.T, f *fakeMux, r *ctlRegistry, d *Driver, signInPath string) {
	t.Helper()
	baseline := time.Unix(1785600500, 0)
	writeCredentialFile(t, signInPath, baseline)

	s, err := d.Subscribe(context.Background(), testCaller, driver.SubscribeFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	f.setCapture("%1", fixtureWorking)
	fire(r.contentFor("alpha💬"), "output")
	awaitSessionState(t, s, "alpha💬", fleet.StatusWorking)

	rotated := baseline.Add(time.Hour)
	if err := os.Chtimes(signInPath, rotated, rotated); err != nil {
		t.Fatal(err)
	}
	f.setCapture("%1", fixtureUnsent)
	fire(r.contentFor("alpha💬"), "output")

	seenAccount := false
	seenAlpha := false
	seenBeta := false
	deadline := time.Now().Add(4 * time.Second)
	for !(seenAccount && seenAlpha && seenBeta) {
		ev, ok := nextWithin(t, s, time.Until(deadline))
		if !ok {
			t.Fatalf("missing events after sign-in: account=%v alpha=%v beta=%v", seenAccount, seenAlpha, seenBeta)
		}
		switch ev.Kind {
		case fleet.EventMachineAccount:
			p, ok := ev.Payload.(fleet.MachineAccountPayload)
			if !ok {
				t.Fatalf("payload type %T, want MachineAccountPayload", ev.Payload)
			}
			if !p.Generation.Equal(rotated) {
				t.Errorf("machine.account generation = %v, want %v", p.Generation, rotated)
			}
			seenAccount = true
		case fleet.EventSessionState:
			p, ok := ev.Payload.(fleet.SessionStatePayload)
			if !ok {
				t.Fatalf("payload type %T, want SessionStatePayload", ev.Payload)
			}
			if p.State.CredentialGeneration == nil || !p.State.CredentialGeneration.Equal(rotated) {
				t.Errorf("%s generation = %v, want %v", p.Ref.ID, p.State.CredentialGeneration, rotated)
			}
			switch {
			case p.Ref.ID == "alpha💬" && p.State.Status == fleet.StatusWaitingInput:
				seenAlpha = true
			case p.Ref.ID == "beta" && p.State.Status == fleet.StatusWaitingInput:
				seenBeta = true
			}
		default:
			t.Fatalf("unexpected event %q", ev.Kind)
		}
	}
}

func TestASignInFileWriteStillAnnouncesMachineAccountAndSessions(t *testing.T) {
	f := twoSessions()
	r := &ctlRegistry{}
	d, _, signInPath := credentialSubDriver(t, f, r, true)
	assertSignInFileWriteAnnouncesMachineAccountAndSessions(t, f, r, d, signInPath)
}

// muster #1018: the default configuration folder's sign-in file named directly
// as the credential path is still a sign-in file, on every platform.
func TestASignInFileNamedAsTheCredentialPathAnnouncesMachineAccountAndSessions(t *testing.T) {
	for _, tc := range []struct {
		name         string
		signInInFile bool
	}{
		{"sign-in in file", true},
		{"no sign-in file", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := twoSessions()
			r := &ctlRegistry{}
			d, _, signInPath := credentialSubDriver(t, f, r, tc.signInInFile)
			d.credentialPath = signInPath
			assertSignInFileWriteAnnouncesMachineAccountAndSessions(t, f, r, d, signInPath)
		})
	}
}

func TestAnAccountFolderAnnouncesOnlyItsSignInFileChanges(t *testing.T) {
	for name, inFile := range folderSignInLayouts {
		t.Run(name, func(t *testing.T) {
			e, _, other := accountListEnv(t)
			e.d.signInInFile = inFile
			ownState := filepath.Join(other, ".claude.json")
			ownSignIn := filepath.Join(other, ".credentials.json")
			at := time.Unix(1785100000, 0)
			if inFile {
				writeCredentialFile(t, ownSignIn, at)
				if err := os.Chtimes(ownState, at.Add(-time.Hour), at.Add(-time.Hour)); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Chtimes(ownState, at, at); err != nil {
				t.Fatal(err)
			}
			startOn(t, e, "on-other", map[string]string{configDirVar: other})
			stateOf := func() fleet.SessionState {
				t.Helper()
				st, err := e.d.State(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "on-other"})
				if err != nil {
					t.Fatal(err)
				}
				return st
			}
			first := stateOf()
			if first.CredentialGeneration == nil || !first.CredentialGeneration.Equal(at) || first.CredentialGenerationSignIn != inFile {
				t.Fatalf("initial state = gen %v signIn=%v, want %v %v", first.CredentialGeneration, first.CredentialGenerationSignIn, at, inFile)
			}

			if inFile {
				// A state-file write does not move a sign-in-file value.
				if err := os.Chtimes(ownState, at.Add(time.Hour), at.Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				same := stateOf()
				if !same.CredentialGeneration.Equal(at) || same.MateriallyDiffers(first) {
					t.Errorf("state write changed sign-in generation: %v", same.CredentialGeneration)
				}
				nextAt := at.Add(2 * time.Hour)
				writeCredentialFile(t, ownSignIn, nextAt)
				next := stateOf()
				if !next.CredentialGeneration.Equal(nextAt) || !next.CredentialGenerationSignIn || !next.MateriallyDiffers(same) {
					t.Errorf("sign-in file change was not material or wrong: gen=%v signIn=%v differs=%v",
						next.CredentialGeneration, next.CredentialGenerationSignIn, next.MateriallyDiffers(same))
				}
				return
			}

			// A newer state file moves the value but is not material alone.
			if err := os.Chtimes(ownState, at.Add(time.Hour), at.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			stateWrite := stateOf()
			if !stateWrite.CredentialGeneration.Equal(at.Add(time.Hour)) || stateWrite.CredentialGenerationSignIn {
				t.Errorf("state write: gen=%v signIn=%v", stateWrite.CredentialGeneration, stateWrite.CredentialGenerationSignIn)
			}
			if stateWrite.MateriallyDiffers(first) {
				t.Error("a folder state-file write was material alone")
			}
			// A newer sign-in file is material again, and switches provenance.
			nextAt := at.Add(2 * time.Hour)
			writeCredentialFile(t, ownSignIn, nextAt)
			signIn := stateOf()
			if !signIn.CredentialGeneration.Equal(nextAt) || !signIn.CredentialGenerationSignIn {
				t.Errorf("sign-in file: gen=%v signIn=%v", signIn.CredentialGeneration, signIn.CredentialGenerationSignIn)
			}
			if !signIn.MateriallyDiffers(stateWrite) {
				t.Error("a folder sign-in file newer than the state file was not material")
			}
		})
	}
}
