//go:build !windows

package tmux

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fakeMuxRecordingArgv writes a shell script that records the argv it was
// started with, then exits. It stands in for the multiplexer at the exec
// boundary so a test can see exactly what the driver dials.
func fakeMuxRecordingArgv(t *testing.T) (bin, argvFile string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "tmux")
	argvFile = filepath.Join(dir, "argv")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$FAKE_MUX_ARGV\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_MUX_ARGV", argvFile)
	return bin, argvFile
}

func readRecordedArgv(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the fake multiplexer never recorded its argv: %v", err)
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
}

// TestControlClientsDialWithU is the fast oracle for #540 at the argv the
// driver actually starts: every control client, on both attach forms, must
// carry -u so a service whose environment has no locale still reads and
// writes non-ASCII session names intact. The live proof is
// TestNonASCIINameWithNoLocaleLiveLinux; this one runs wherever the tests do.
func TestControlClientsDialWithU(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		dial func(t *testing.T, bin string) []string
		want []string
	}{
		{
			name: "command channel modern attach",
			dial: func(t *testing.T, bin string) []string {
				t.Helper()
				conn, err := dialCmdReal(bin, "", false)
				if err != nil {
					t.Fatal(err)
				}
				conn.close()
				return readRecordedArgv(t, os.Getenv("FAKE_MUX_ARGV"))
			},
			want: []string{"-u", "-C", "attach-session", "-f", "ignore-size,no-output,read-only"},
		},
		{
			name: "command channel legacy attach",
			dial: func(t *testing.T, bin string) []string {
				t.Helper()
				conn, err := dialCmdReal(bin, "", true)
				if err != nil {
					t.Fatal(err)
				}
				conn.close()
				return readRecordedArgv(t, os.Getenv("FAKE_MUX_ARGV"))
			},
			want: []string{"-u", "-C", "attach-session", "-r"},
		},
		{
			name: "content client",
			dial: func(t *testing.T, bin string) []string {
				t.Helper()
				conn, err := dialReal(ctx, bin, "build✨")
				if err != nil {
					t.Fatal(err)
				}
				_ = conn.Close()
				return readRecordedArgv(t, os.Getenv("FAKE_MUX_ARGV"))
			},
			want: []string{"-u", "-C", "attach-session", "-t", "build✨"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin, _ := fakeMuxRecordingArgv(t)
			got := tc.dial(t, bin)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("dial argv = %q, want %q; a control client without -u\n"+
					"writes every non-ASCII character as \"_\" when no locale is set (#540)",
					got, tc.want)
			}
		})
	}
}
