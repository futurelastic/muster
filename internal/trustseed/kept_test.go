package trustseed

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// muster #981: sessions created back to back lost their trust seed, so they
// stopped on the folder-trust dialog. Two ways: the create's one write was
// abandoned because the state file had changed, or it was written and a runtime
// that had read the file earlier wrote it back without the new entry.

// seedFixture is a state file, a trust root and one folder under it.
func seedFixture(t *testing.T) (s *Seeder, statePath, folder string, cl *capturedLog) {
	t.Helper()
	home := tempHome(t)
	statePath = filepath.Join(home, ".claude.json")
	writeState(t, statePath, nil)
	root := filepath.Join(home, "projects")
	folder = filepath.Join(root, "one")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	cl = &capturedLog{}
	s = New(statePath, home, []string{root})
	s.logf = cl.logf
	return s, statePath, folder, cl
}

// otherWrite replaces the state file as something else would, with a time that
// is certain to differ from the one before.
func otherWrite(t *testing.T, statePath, content string, at time.Time) {
	t.Helper()
	if err := os.WriteFile(statePath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(statePath, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestSeedPathTriesAgainWhenItsWriteIsAbandoned(t *testing.T) {
	s, statePath, folder, _ := seedFixture(t)
	raced := false
	s.afterRead = func() {
		if raced {
			return
		}
		raced = true
		otherWrite(t, statePath, `{"projects":{"/another":{"hasTrustDialogAccepted":true}}}`, time.Now().Add(time.Hour))
	}

	if err := s.SeedPath(folder); err != nil {
		t.Fatal(err)
	}
	wantAllThreeTrue(t, projectEntry(t, statePath, folder), "after one abandoned write")
	if !hasProject(t, statePath, "/another") {
		t.Error("the other writer's entry was lost")
	}
	if got := s.Counters()[CounterLostRace]; got != 1 {
		t.Errorf("lost_race = %d, want 1", got)
	}
}

// A runtime saving its state file makes "<file>.lock", reads, writes and removes
// it. The one here has read before the create's seed and writes after it.
func TestTheSeedIsNotWrittenBackOverByARuntimeSavingAtTheSameTime(t *testing.T) {
	s, statePath, folder, _ := seedFixture(t)
	lock := statePath + ".lock"
	if err := os.Mkdir(lock, 0o755); err != nil {
		t.Fatal(err)
	}
	read, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}

	seeded := make(chan error, 1)
	go func() { seeded <- s.SeedPath(folder) }()

	// Long enough for a seed that takes no lock to have written.
	time.Sleep(200 * time.Millisecond)
	var doc map[string]any
	if err := json.Unmarshal(read, &doc); err != nil {
		t.Fatal(err)
	}
	doc["numStartups"] = 7
	back, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	otherWrite(t, statePath, string(back), time.Now().Add(time.Hour))
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-seeded:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the seed never finished")
	}
	wantAllThreeTrue(t, projectEntry(t, statePath, folder), "after a runtime's save")
	if got := string(readState(t, statePath)["numStartups"]); got != "7" {
		t.Errorf("numStartups = %s, want the runtime's 7", got)
	}
}
