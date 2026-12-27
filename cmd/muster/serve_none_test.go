package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// startServe runs `muster serve` as a child process under env and returns it
// with its stderr scanner. The child is killed when the test ends.
func startServe(t *testing.T, env ...string) (*exec.Cmd, *bufio.Scanner) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "serve")
	// muster #706: a child service places nothing, so no test run makes a scope.
	// muster #953: and loads no delivery module of the machine the tests run on —
	// a real one writes into the state directory while the test is removing it.
	cmd.Env = append(os.Environ(), append([]string{asMainEnv + "=1", "FLEET_SESSION_SLICE=", "FLEET_DELIVERY_MODULES="}, env...)...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd, bufio.NewScanner(stderr)
}

// muster #953: what the environment of whoever runs the tests names as a delivery
// module does not reach the child. The module here is not installed, so a child
// that did inherit the name says it skipped it.
func TestStartServeLoadsNoInheritedDeliveryModule(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake multiplexer is a shell script")
	}
	t.Setenv("FLEET_DELIVERY_MODULES", "not-installed")
	bin, _, release := fakeMultiplexer(t)
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, sc := startServe(t,
		"FLEET_RUNTIME=tmux", "FLEET_TMUX_BIN="+bin, "FLEET_TMUX_SANDBOX=off",
		"FLEET_TOKEN=secret", "FLEET_MACHINE=testbox", "FLEET_ADDR=127.0.0.1:0",
		"FLEET_LOG_FILE=", "FLEET_STATE_DIR=", "FLEET_RECORD_ROOT=", "FLEET_PROCESS_SESSIONS_ROOT=",
		"FLEET_CREDENTIAL_PATH=", "FLEET_RUNTIME_OPENCODE=", "FLEET_CONFIG=", "FLEET_PEERS=",
		"FLEET_EXTRA_DIR=", "FLEET_TRUST_ROOTS=", "FLEET_DEFAULT_RUNTIME=")
	lines := scanLines(sc)
	timeout := time.After(30 * time.Second)
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("the service exited before it listened")
			}
			if strings.Contains(l, "delivery module") {
				t.Fatalf("the child read the tests' own module switch: %s", l)
			}
			if listeningRe.MatchString(l) {
				return
			}
		case <-timeout:
			t.Fatal("the service did not start listening")
		}
	}
}

var listeningRe = regexp.MustCompile(`listening on (127\.0\.0\.1:\d+) `)

// TestServeWithNoLocalDriver is the oracle for FLEET_RUNTIME=none: the service
// starts with nothing registered, lists no runtimes, and answers. Runs on every
// platform because "none" is not Windows-specific; only its being the default is.
func TestServeWithNoLocalDriver(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "muster.log")
	_, sc := startServe(t,
		"FLEET_RUNTIME=none", "FLEET_TOKEN=secret", "FLEET_MACHINE=testbox",
		"FLEET_ADDR=127.0.0.1:0", "FLEET_LOG_FILE="+logPath,
		// An inherited opencode switch would register a runtime and defeat the test.
		"FLEET_RUNTIME_OPENCODE=", "FLEET_STATE_DIR=", "FLEET_CONFIG=", "FLEET_PEERS=")

	var addr string
	deadline := time.After(20 * time.Second)
	lines := make(chan string)
	go func() {
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
wait:
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("the service exited before it listened")
			}
			if m := listeningRe.FindStringSubmatch(l); m != nil {
				addr = m[1]
				break wait
			}
		case <-deadline:
			t.Fatal("the service did not start listening")
		}
	}

	req, _ := http.NewRequest("GET", "http://"+addr+"/v1/runtimes", nil)
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /v1/runtimes = %d", resp.StatusCode)
	}
	var body struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 0 {
		t.Errorf("a service with no local driver listed %d runtimes: %s", len(body.Items), body.Items)
	}

	// FLEET_LOG_FILE got the same log the console did.
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logged), "FLEET_RUNTIME=none") || !strings.Contains(string(logged), "listening on") {
		t.Errorf("log file = %q", logged)
	}
}
