//go:build unix

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// oneSessionMultiplexer stands in for the terminal multiplexer with one session,
// "kept", on the service's own server (the calls that carry -L) and nothing on
// the default one. It answers a listing in the format it is asked for.
func oneSessionMultiplexer(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "mux")
	script := `#!/bin/sh
own=
if [ "$1" = -L ]; then own=1; shift 2; fi
case "$1" in
-V) echo "tmux 3.7a" ;;
list-panes)
	[ -n "$own" ] || exit 0
	for format in "$@"; do :; done
	sep=${format#*'#{session_name}'}
	sep=${sep%%'#{pane_id}'*}
	end=${format##*'}'}
	for field in kept %1 /tmp 4242 '1700000000$1' 0 '' sh 1 '' ''; do
		printf '%s%s' "$field" "$sep"
	done
	printf '%s\n' "$end"
	;;
*) ;;
esac
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// muster #920, through the real start: a state directory at mode 000, with the
// lock file in it at 000, is given back to its owner before the lock is taken.
// The service starts, says so once, and the session it had recorded is adopted.
// The log file sits in the same directory, as it does in an installed unit.
func TestServeRepairsAClosedStateDirectory(t *testing.T) {
	bin := oneSessionMultiplexer(t)
	dir := filepath.Join(t.TempDir(), "state")
	logPath, lockPath := filepath.Join(dir, "muster.log"), filepath.Join(dir, "muster.lock")
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700); _ = os.Chmod(lockPath, 0o600) })

	// run starts the service on dir and returns what it logged up to the line
	// that opens changes, and the sessions it lists. The child is then killed.
	run := func() (string, []string) {
		t.Helper()
		cmd, sc := startServe(t,
			"FLEET_RUNTIME=tmux", "FLEET_TMUX_BIN="+bin, "FLEET_TMUX_SANDBOX=off",
			"FLEET_TOKEN=secret", "FLEET_MACHINE=testbox", "FLEET_ADDR=127.0.0.1:0",
			"FLEET_LOG_FILE="+logPath, "FLEET_STATE_DIR="+dir,
			"FLEET_RECORD_ROOT=", "FLEET_PROCESS_SESSIONS_ROOT=", "FLEET_CREDENTIAL_PATH=",
			"FLEET_RUNTIME_OPENCODE=", "FLEET_CONFIG=", "FLEET_PEERS=", "FLEET_EXTRA_DIR=",
			"FLEET_TRUST_ROOTS=", "FLEET_DEFAULT_RUNTIME=")
		lines := scanLines(sc)
		var said []string
		var addr string
		timeout := time.After(30 * time.Second)
	read:
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					t.Fatalf("the service exited; it said %q", said)
				}
				said = append(said, l)
				if m := listeningRe.FindStringSubmatch(l); m != nil {
					addr = m[1]
				}
				if strings.Contains(l, "changes to sessions are accepted") {
					break read
				}
			case <-timeout:
				t.Fatalf("the service did not finish starting; it said %q", said)
			}
		}
		req, err := http.NewRequest("GET", "http://"+addr+"/v1/sessions", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret")
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(body.Items))
		for i, s := range body.Items {
			ids[i] = s.ID
		}
		_ = cmd.Process.Kill()
		for range lines {
		}
		_ = cmd.Wait()
		return strings.Join(said, "\n"), ids
	}

	first, _ := run()
	if strings.Contains(first, "(#920)") {
		t.Fatalf("a directory with its bits in place was reported as repaired: %s", first)
	}

	if err := os.Chmod(lockPath, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}

	second, ids := run()
	if len(ids) != 1 || ids[0] != "kept" {
		t.Errorf("sessions after the repair = %q, want the one it had", ids)
	}
	if !strings.Contains(second, "adopted=1 orphaned=0 vanished=0") {
		t.Errorf("the recorded session was not adopted: %s", second)
	}
	var repairs []string
	for _, l := range strings.Split(second, "\n") {
		if strings.Contains(l, "(#920)") {
			repairs = append(repairs, l)
		}
	}
	if len(repairs) != 1 || !strings.Contains(repairs[0], dir+" mode 0000 is now 0700") ||
		!strings.Contains(repairs[0], lockPath+" mode 0000 is now 0600") {
		t.Errorf("repair lines = %q, want one naming the directory and both modes", repairs)
	}
	for path, want := range map[string]os.FileMode{dir: 0o700, lockPath: 0o600} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v, %v; want mode %#o", path, fi, err, want)
		}
	}
}
