package kit

import (
	"errors"
	"fmt"
	"strings"
)

// PinOf returns a session's pin for "model" or "effort", or nil.
func PinOf(sess *Session, kind string) *Pin {
	if sess == nil || sess.Pins == nil {
		return nil
	}
	switch kind {
	case "model":
		return sess.Pins.Model
	case "effort":
		return sess.Pins.Effort
	}
	return nil
}

// PinHonoured reports whether the runtime said it applied want.
func PinHonoured(sess *Session, kind, want string) error {
	pin := PinOf(sess, kind)
	switch {
	case pin == nil:
		return fmt.Errorf("the session pins no %s after a turn", kind)
	case pin.Honoured == nil:
		return fmt.Errorf("the %s %q is still unconfirmed after a turn (source %q)", kind, want, pin.Source)
	case !*pin.Honoured:
		return fmt.Errorf("the %s %q was not honoured: %q was applied", kind, want, pin.Applied)
	case pin.Applied != want:
		return fmt.Errorf("the %s pin reads %q, want %q", kind, pin.Applied, want)
	}
	return nil
}

// Entry is one entry of a session's record, as far as the cells read it.
type Entry struct {
	Kind string     `json:"kind"`
	Role string     `json:"role"`
	Text string     `json:"text"`
	Tool *ToolEntry `json:"tool"`
}

// ToolEntry is a call and its result.
type ToolEntry struct {
	Name   string `json:"name"`
	Result string `json:"result"`
	Status string `json:"status"`
}

// UserEntries counts the record's user messages that hold marker.
func UserEntries(entries []Entry, marker string) int {
	n := 0
	for _, e := range entries {
		if e.Role == "user" && strings.Contains(e.Text, marker) {
			n++
		}
	}
	return n
}

// ExactlyOnce judges how often a message a person sent is in the record.
func ExactlyOnce(entries []Entry, marker string) error {
	switch n := UserEntries(entries, marker); n {
	case 1:
		return nil
	case 0:
		return errors.New("the message is not in the record: it was lost")
	default:
		return fmt.Errorf("the message is in the record %d times: it was delivered more than once", n)
	}
}

// ToolResults returns the results of the record's tool calls, in order.
func ToolResults(entries []Entry) []string {
	var out []string
	for _, e := range entries {
		if e.Tool != nil && e.Tool.Result != "" {
			out = append(out, e.Tool.Result)
		}
	}
	return out
}

// Marked returns the text after `mark=` on the first line of any tool result
// that has it. A cell has a command print what it found that way, so the answer
// is read from the command and never from what the model says of it.
func Marked(entries []Entry, mark string) (string, bool) {
	for _, result := range ToolResults(entries) {
		for _, line := range strings.Split(result, "\n") {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(line), mark+"="); ok {
				return rest, true
			}
		}
	}
	return "", false
}
