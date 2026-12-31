package tmux

import (
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// While a turn waits on the API, the runtime draws a countdown row in place of
// its spinner line (muster#835). The rows are as 2.1.358 drew them on Linux,
// except where a case says otherwise.

// retryScreen puts transcript rows above an empty composer. The mode indicator
// offers to interrupt while a turn runs and not after it (muster#1011), so a
// screen says which it is.
func retryScreen(running bool, rows ...string) string {
	rule := strings.Repeat("─", 80)
	footer := "  ⏸ manual mode on · ? for shortcuts"
	if running {
		footer = "  ⏸ manual mode on · esc to interrupt"
	}
	return "❯ please carry on\n\n" + strings.Join(rows, "\n") + "\n" +
		rule + "\n❯ \n" + rule + "\n" + footer
}

func TestRetryStatusReadsAsWorking(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []string
		want fleet.Status
	}{
		{"API wait", []string{"✻ Waiting for API response · will retry in 4m 11s · check your network"}, fleet.StatusWorking},
		{"overloaded", []string{"✻ 529 Overloaded · retrying in 3s · attempt 4/10"}, fleet.StatusWorking},
		{"server error", []string{"✻ 500 Internal server error · retrying in 1s · attempt 3/10"}, fleet.StatusWorking},
		{"rate limited", []string{"✻ Rate limited · retrying in 1s · attempt 4/10"}, fleet.StatusWorking},
		{"dropped connection", []string{"✻ Connection dropped (ECONNRESET) · retrying in 13s · attempt 6/10"}, fleet.StatusWorking},
		{"another animation frame", []string{"✢ 529 Overloaded · retrying in 3s · attempt 4/10"}, fleet.StatusWorking},
		{
			"wrapped before the countdown",
			[]string{"✻ Connection refused — a firewall or proxy may be blocking it (ECONNREFUSED) · ", "  retrying in 4s · attempt 4/10"},
			fleet.StatusWorking,
		},
		{
			"wrapped inside the countdown",
			[]string{"✻ Waiting for API response · will retry", "  in 3m 51s · check your network"},
			fleet.StatusWorking,
		},
		{
			// The note is drawn under the row; its wording here is made up
			// to hold " for ", which the scan would read as finished.
			"a note under the row that reads like a finished turn",
			[]string{"✻ 529 Overloaded · retrying in 3s · attempt 4/10", "  ⎿  If it persists, check the status page for your provider."},
			fleet.StatusWorking,
		},
		{
			"an earlier turn finished above",
			[]string{"✻ Worked for 2m 7s", "", "❯ and again", "✻ 529 Overloaded · retrying in 3s · attempt 4/10"},
			fleet.StatusWorking,
		},

		{
			// A retry is a running turn, so a refusal left from an earlier
			// one, above an earlier answer, does not block the session.
			"an earlier refusal above",
			[]string{"● Earlier answer.", "", "❯ go on", "  ⎿  You've hit your 5-hour limit · resets 3pm", "",
				"❯ again", "✻ 529 Overloaded · retrying in 3s · attempt 4/10"},
			fleet.StatusWorking,
		},

		{"a finished turn", []string{"✻ Worked for 2m 7s"}, fleet.StatusIdle},
		{
			"an answer quoting the row",
			[]string{"● The log said: 529 Overloaded · retrying in 3s · attempt 4/10", "✻ Worked for 2m 7s"},
			fleet.StatusIdle,
		},
		{
			"a finished turn after an answer quoting the row",
			[]string{"⏺ It printed", "  529 Overloaded · retrying in 3s · attempt 4/10", "✻ Worked for 2m 7s"},
			fleet.StatusIdle,
		},
		{
			"an earlier message quoting the row",
			[]string{"✻ Worked for 2m 7s", "❯ why does it say · retrying in 3s · attempt 4/10"},
			fleet.StatusIdle,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := classify(retryScreen(tc.want == fleet.StatusWorking, tc.rows...), true)
			if st.Status != tc.want {
				t.Errorf("status = %s (%s), want %s", st.Status, st.Evidence, tc.want)
			}
		})
	}
}

// The words before the countdown can be an endpoint's own error text, and the
// note under the row can name a host. Neither may reach a public fixture.
func TestRedactKeepsOnlyTheRuntimesRetryWords(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  string
		kept bool
	}{
		{"a measured row", "✻ 529 Overloaded · retrying in 3s · attempt 4/10", true},
		{"a measured row, wrapped", "✻ Waiting for API response · will retry\n  in 3m 51s · check your network", true},
		{"an endpoint's own words", "✻ 429 Quota of team private-name exceeded · retrying in 3s · attempt 4/10", false},
		{"the note under the row", "  ⎿  If it persists, check your inference gateway (private-name:443).", false},
		{"words after the countdown", "✻ 529 Overloaded · retrying in 3s · attempt 4/10 private-name", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactCapture(tc.row)
			if tc.kept && got != tc.row {
				t.Errorf("RedactCapture(%q) = %q, want it unchanged", tc.row, got)
			}
			if !tc.kept && strings.Contains(got, "private-name") {
				t.Errorf("RedactCapture(%q) = %q, kept the private words", tc.row, got)
			}
		})
	}
}
