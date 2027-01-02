package codex

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
)

// Operator instruction files (muster #1037).
//
// A codex session's home belongs to its seat, so it reads no instruction file the
// service user keeps, and Codex has no setting that names one: the operator's rules
// never reach the model. For the opencode runtime the same gap was closed with
// opencode.instructions (muster #504); this is the codex form of it, with the same
// rules and the same bounds:
//
//   - The PATHS are fixed at start (a change needs a restart); what the files hold is
//     read again on EVERY create, so editing one needs none.
//   - A file that cannot be used REFUSES the create, with the reason. It is never
//     skipped: a session that was meant to run under the operator's rules and silently
//     ran without them is the failure this exists to prevent. The reason names the file
//     and what is wrong with it, never what it holds.
//
// The text reaches the model as the thread's developer instructions, in front of the
// definition and the text of the contextRef (agentspec.go, developerText). It is kept
// with the session, like the definition, and sent again as it was on every start
// (session.go, keptContext): a session keeps what it started with, and the files are
// not read again on a resume. It is visible to the session, like any instruction file:
// it is not a secret channel, and it is never logged.

// instructionsMaxBytes bounds one operator instruction file, as opencode.instructions
// does (muster #504). A rules file is prose a model reads on every turn; a megabyte is
// far past any real one and keeps a wrong path (a log, a database) from being read into
// memory.
const instructionsMaxBytes = 1 << 20

// instructionsMaxTotalBytes bounds every instruction file together. They reach the
// model as ONE developer text with the definition and the memory index, so the three
// limits are stated together and checked as one (muster #1037).
const instructionsMaxTotalBytes = 1 << 20

// ReadInstructions reads the operator's instruction files for one create, in the order
// listed and joined by a blank line, "" for none. It is the same read the driver makes
// at every create, so `muster doctor` and a create agree. The error says which file
// cannot be used and what is wrong with it; it never quotes what the file holds.
func ReadInstructions(paths []string) (string, error) {
	if len(paths) == 0 {
		return "", nil
	}
	var out []string
	total := 0
	for _, path := range paths {
		text, err := readInstruction(path)
		if err != nil {
			return "", err
		}
		if total += len(text); total > instructionsMaxTotalBytes {
			return "", fmt.Errorf("the operator's instruction files together are larger than %d bytes, with %q", instructionsMaxTotalBytes, path)
		}
		out = append(out, text)
	}
	return strings.Join(out, "\n\n"), nil
}

// readInstruction reads and checks one instruction file. The error says what is wrong
// with it in words an operator can act on; it never quotes the file's content.
func readInstruction(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("the operator's instruction file %q is not an absolute path", path)
	}
	info, err := os.Stat(path) // follows a link: the operator may keep one
	if err != nil {
		return "", fmt.Errorf("the operator's instruction file cannot be read: %w", err)
	}
	// Before opening: opening a named pipe blocks until something writes to it.
	if !info.Mode().IsRegular() {
		kind := "not a regular file"
		if info.IsDir() {
			kind = "a directory, not a file"
		}
		return "", fmt.Errorf("the operator's instruction file %q is %s", path, kind)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("the operator's instruction file cannot be read: %w", err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, instructionsMaxBytes+1))
	if err != nil {
		return "", fmt.Errorf("the operator's instruction file cannot be read: %w", err)
	}
	switch {
	case len(raw) > instructionsMaxBytes:
		return "", fmt.Errorf("the operator's instruction file %q is larger than %d bytes", path, instructionsMaxBytes)
	case len(strings.TrimSpace(string(raw))) == 0:
		// Nothing to follow is a file that was truncated or never filled in, which is
		// a session that would run without its rules.
		return "", fmt.Errorf("the operator's instruction file %q is empty", path)
	case !utf8.Valid(raw):
		return "", fmt.Errorf("the operator's instruction file %q is not UTF-8 text", path)
	}
	return string(raw), nil
}

// operatorInstructionsFor reads this machine's instruction files for one create. Called
// before any side effect. "" when none are configured.
func (d *Driver) operatorInstructionsFor() (string, error) {
	text, err := ReadInstructions(d.instructionFiles)
	if err != nil {
		// The operator's file is at fault, not the request: retrying the same create
		// cannot help until it is repaired (the same kind the operator's guard answers
		// with).
		return "", &fleet.Error{
			Kind: fleet.ErrorUnsupported,
			Message: "create: " + err.Error() + " (the machine's codex instruction files); " +
				"an operator must repair that, and retrying this create will not help until they do",
			Machine: d.machine,
		}
	}
	return text, nil
}
