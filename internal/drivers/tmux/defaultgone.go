package tmux

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// muster #868: evidence that a refused server is gone. It began with the default
// server and judges the service's own too (muster #960).
//
// Only one refusal is ambiguous: `no server running on <path>`. The others keep
// their meaning — a missing socket file (`error connecting to <path> (No such
// file or directory)`) and an empty successful listing both mean "no sessions",
// and `no current target` means a server that holds none.
//
//   - On Linux and every platform but macOS a full accept queue makes `connect`
//     wait, not refuse; so a refusal means nobody is listening and the server
//     is gone.
//   - On macOS a full queue refuses, so the kernel's unix-socket table is asked
//     whether the path named in the refusal is still bound. Present means the
//     server is alive but not answering; absent means it is gone.
//
// The check keeps no state, so a first start, an upgrade and a restart behave
// alike. Any doubt reads as "unread", which is the safe side.

// defaultRefusalEvidenceTimeout bounds the refusal check so it cannot spend the
// caller's whole time.
const defaultRefusalEvidenceTimeout = 2 * time.Second

// socketTableRun, when non-nil, replaces the command that reads the kernel's
// unix-socket table (muster #868). It is handed the control path whose presence
// makes its output trustworthy, so a test can build a table for every case
// without running the real command. Tests only; nil runs netstatUnixSockets.
type socketTableRunFunc func(ctx context.Context, control string) ([]byte, error)

// netstatUnixSockets reads the kernel's table of unix sockets on macOS. The
// control path is not needed: the tool prints every bound socket.
func netstatUnixSockets(ctx context.Context, _ string) ([]byte, error) {
	return runExec(ctx, "/usr/sbin/netstat", "-an", "-f", "unix")
}

// socketControlFunc, when non-nil on a Driver, stands in, in tests, for the
// control listener the table must be able to name (muster #868). Tests only.
type socketControlFunc func() (net.Listener, string, func(), error)

// controlSocket binds a control unix socket in a fresh temporary directory and
// returns it, its path, and a cleanup. The table prints resolved paths, so the
// directory is resolved here too.
func controlSocket() (net.Listener, string, func(), error) {
	dir, err := os.MkdirTemp("", "muster-socktab-")
	if err != nil {
		return nil, "", nil, err
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	control := filepath.Join(dir, "c")
	ln, err := net.Listen("unix", control)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, "", nil, err
	}
	return ln, control, func() { _ = os.RemoveAll(dir) }, nil
}

// noServerRunningPath returns the socket path named in a `no server running on
// <path>` refusal — the one refusal that may mean either a stopped server with
// a full accept queue or a server that is gone (muster #868).
func noServerRunningPath(err error) (string, bool) {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return "", false
	}
	for _, line := range strings.Split(string(exitErr.Stderr), "\n") {
		line = strings.TrimSpace(line)
		if path, ok := strings.CutPrefix(line, "no server running on "); ok {
			// Older versions add another sentence; only the first word is the
			// path (a socket path holds no space in practice).
			if i := strings.IndexByte(path, ' '); i >= 0 {
				path = path[:i]
			}
			return strings.TrimSpace(path), true
		}
	}
	return "", false
}

// darwin reports whether the host is macOS, from the driver's own field when a
// test set one (servercontext.go) and the build's target otherwise.
func (d *Driver) darwin() bool {
	goos := d.goos
	if goos == "" {
		goos = runtime.GOOS
	}
	return goos == "darwin"
}

// serverGone reports whether a refusal is evidence the server is really gone
// rather than a stopped server whose accept queue is full (muster #868).
func (d *Driver) serverGone(ctx context.Context, path string) bool {
	if !d.darwin() {
		// A full queue waits rather than refuses here, so a refusal means
		// nobody listens.
		return true
	}
	// macOS refuses on a full queue, so the socket table must show the path
	// gone before the refusal is believed.
	return d.socketTableConfirmsAbsent(ctx, path)
}

// socketTableConfirmsAbsent asks the kernel's unix-socket table whether path is
// still bound. It is true only when the table can be trusted AND shows the path
// gone: any doubt (the command failed, or it did not show a listener this
// function opened itself) is reported as false, so the safe answer is "unread".
func (d *Driver) socketTableConfirmsAbsent(ctx context.Context, path string) bool {
	// The control: a listener of our own, bound before the table is read. If
	// the command cannot show this one, it cannot be trusted about the server's.
	make := d.socketControl
	if make == nil {
		make = controlSocket
	}
	ln, control, cleanup, err := make()
	if err != nil {
		return false
	}
	defer ln.Close()
	if cleanup != nil {
		defer cleanup()
	}

	run := d.socketTableRun
	if run == nil {
		run = netstatUnixSockets
	}
	out, err := run(ctx, control)
	if err != nil {
		return false
	}
	text := string(out)
	if !tableNames(text, control) {
		// The command did not show a listener we know exists: it cannot be
		// trusted to show the server's, so the answer is "unread".
		return false
	}
	return !tableNames(text, path)
}

// tableNames reports whether text, a kernel socket table, names path. A path
// under a symlinked directory may appear resolved, so both forms are looked
// for.
func tableNames(text, path string) bool {
	if strings.Contains(text, path) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != path {
		return strings.Contains(text, resolved)
	}
	return false
}
