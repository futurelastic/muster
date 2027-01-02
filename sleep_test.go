package fleet

import (
	"strings"
	"testing"
	"time"
)

// muster #1026: the three shapes a sleep time has (empty, "never", a duration of
// zero or more), and the values the boundary refuses before any driver sees them.
func TestSleepAfterValidate(t *testing.T) {
	atLimit := SleepAfter(strings.Repeat("1ms", 10) + "1s") // exactly SleepAfterMaxBytes, and it parses
	if len(atLimit) != SleepAfterMaxBytes {
		t.Fatalf("the fixture is %d bytes, want %d", len(atLimit), SleepAfterMaxBytes)
	}
	overLimit := SleepAfter(strings.Repeat("1ms", 11)) // one byte over, and it would otherwise parse
	if len(overLimit) != SleepAfterMaxBytes+1 {
		t.Fatalf("the fixture is %d bytes, want %d", len(overLimit), SleepAfterMaxBytes+1)
	}

	cases := []struct {
		name string
		in   SleepAfter
		ok   bool
		want time.Duration // only read when ok and IsSleepTime
	}{
		{"not said", "", true, 0},
		{"never", SleepNever, true, 0},
		{"as soon as the answer is done", "0s", true, 0},
		{"five minutes", "5m", true, 5 * time.Minute},
		{"the caller's own spelling", "1m30s", true, 90 * time.Second},
		{"at the byte limit", atLimit, true, time.Second + 10*time.Millisecond},
		{"negative", "-5m", false, 0},
		{"unparsable word", "soon", false, 0},
		{"a bare number with no unit", "300", false, 0},
		{"a unit with no number", "m", false, 0},
		{"over the byte limit", overLimit, false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.in.Validate()
			if c.ok && err != nil {
				t.Fatalf("Validate(%q) = %v, want nil", c.in, err)
			}
			if !c.ok {
				if err == nil {
					t.Fatalf("Validate(%q) = nil, want a refusal", c.in)
				}
				if strings.Contains(err.Error(), "\n") {
					t.Errorf("the refusal has a newline in it: %q", err.Error())
				}
				return
			}

			wantSleepTime := c.in != "" && c.in != SleepNever
			if got := c.in.IsSleepTime(); got != wantSleepTime {
				t.Errorf("IsSleepTime(%q) = %v, want %v", c.in, got, wantSleepTime)
			}
			got, isTime := c.in.Duration()
			if isTime != wantSleepTime {
				t.Errorf("Duration(%q) second result = %v, want %v", c.in, isTime, wantSleepTime)
			}
			if isTime && got != c.want {
				t.Errorf("Duration(%q) = %s, want %s", c.in, got, c.want)
			}
		})
	}
}

// An over-long value is refused for its length, not because it failed to parse:
// the boundary must not let 40 bytes of arithmetic reach a driver.
func TestSleepAfterOverLongNamesTheLimit(t *testing.T) {
	err := SleepAfter(strings.Repeat("1ms", 11)).Validate()
	if err == nil {
		t.Fatal("a 33-byte sleep time was accepted")
	}
	if !strings.Contains(err.Error(), "32-byte") {
		t.Errorf("the refusal does not name the limit: %q", err)
	}
}
