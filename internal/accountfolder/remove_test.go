package accountfolder

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestRemoveDeletesTheFolderAndFollowsNoLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege on Windows")
	}
	base := t.TempDir()
	cfg, root := filepath.Join(base, "cfg"), filepath.Join(base, "accounts")
	f := New(Options{Root: root, ConfigDir: cfg, ProjectsDir: filepath.Join(cfg, "projects"),
		SessionsDir: filepath.Join(cfg, "sessions"), StateFile: filepath.Join(base, ".claude.json")})
	shared := filepath.Join(cfg, "projects", "a.jsonl")
	for path, body := range map[string]string{shared: "kept", filepath.Join(cfg, "settings.json"): "{}"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	work := filepath.Join(root, "work")
	if _, err := f.Prepare(work); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(SignInFileIn(work), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := f.Remove(work); err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(root); err != nil || len(left) != 0 {
		t.Errorf("left in the root: %v, %v", left, err)
	}
	for _, path := range []string{shared, filepath.Join(cfg, "settings.json")} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("a shared file went with the account: %v", err)
		}
	}
	if err := f.Remove(work); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("removing a folder that is gone: %v", err)
	}
	for _, path := range []string{root, cfg, filepath.Join(root, ".adding-x"), filepath.Join(work, "below")} {
		if f.Remove(path) == nil {
			t.Errorf("removed %q, which is no account folder", path)
		}
	}
}

func TestSweepRemovedTakesOnlyWhatARemoveLeft(t *testing.T) {
	root := t.TempDir()
	f := New(Options{Root: root, ConfigDir: t.TempDir(), ProjectsDir: t.TempDir()})
	for _, name := range []string{"work", stagingPrefix + "n", removingPrefix + "work-1"} {
		if err := os.MkdirAll(filepath.Join(root, name, "d"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.SweepRemoved(); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(root)
	if err != nil || len(left) != 2 || left[0].Name() != stagingPrefix+"n" || left[1].Name() != "work" {
		t.Errorf("left: %v, %v", left, err)
	}
}
