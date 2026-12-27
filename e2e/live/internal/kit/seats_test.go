package kit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func refusal(status int, reason string) string {
	return `{"error":{"kind":"conflict","message":"refused","reason":"` + reason + `"}}`
}

func TestPeakSeats(t *testing.T) {
	for id, want := range map[string]int{"L1": 1, "F1": 2, "F4-s5": 2, "X4": 2, "X5": 1, "C8": 0, "D2": 1} {
		if got := PeakSeats(id); got != want {
			t.Errorf("PeakSeats(%q) = %d, want %d", id, got, want)
		}
	}
}

func TestSeatRefusal(t *testing.T) {
	err := &StatusError{Status: 409, Body: []byte(refusal(409, ReasonNoFreeSeat))}
	skip, ok := Skipped(SeatRefusal(err, RuntimeCodex, "m1", "F3"))
	if !ok || !strings.Contains(skip.Reason, "needs 2 free seat(s)") {
		t.Fatalf("no-free-seat: skip=%v reason=%q", ok, skip.Reason)
	}
	err.Body = []byte(refusal(409, ReasonSignInRequired))
	if _, ok := Skipped(SeatRefusal(err, RuntimeCodex, "m1", "L1")); !ok {
		t.Error("sign-in-required is not a skip")
	}
	for _, other := range []error{
		&StatusError{Status: 409, Body: []byte(refusal(409, "name-in-use"))},
		&StatusError{Status: 501, Body: []byte(refusal(501, ReasonNoFreeSeat))},
		errors.New("transport"),
		nil,
	} {
		if got := SeatRefusal(other, RuntimeCodex, "m1", "L1"); got != nil {
			t.Errorf("%v was classified as %v", other, got)
		}
	}
}

// createRig is a service that records the create bodies it is sent and answers
// each with one status and body.
func createRig(t *testing.T, status int, answer string) (*Sessions, *[]map[string]any) {
	t.Helper()
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := map[string]any{}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("create body: %v", err)
		}
		bodies = append(bodies, body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	s := NewSessions(NewClient(srv.URL, "t", 0), "run")
	s.MaxPerMachine = 100
	return s, &bodies
}

func TestCreateNamesASandboxWhereTheRuntimeNeedsOne(t *testing.T) {
	s, bodies := createRig(t, 201, `{"id":"s1"}`)
	codex := Cell{Target: "m1", Runtime: RuntimeCodex}
	other := Cell{Target: "m1", Runtime: "claude-code"}
	cases := []struct {
		name string
		opts CreateOpts
		want string
	}{
		{"filled", CreateOpts{Cell: codex}, `{"network":"open"}`},
		{"own", CreateOpts{Cell: codex, Sandbox: map[string]any{}}, `{}`},
		{"refusal cell", CreateOpts{Cell: codex, NoSandbox: true}, ``},
		{"posture", CreateOpts{Cell: codex, Posture: map[string]any{"attendance": "unattended"}}, ``},
		{"other runtime", CreateOpts{Cell: other}, ``},
	}
	for i, c := range cases {
		if _, err := s.Create(context.Background(), c.opts); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := ""
		if v, ok := (*bodies)[i]["sandbox"]; ok {
			raw, _ := json.Marshal(v)
			got = string(raw)
		}
		if got != c.want {
			t.Errorf("%s: sandbox = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestCreateWithNoFreeSeatIsASkip(t *testing.T) {
	s, _ := createRig(t, 409, refusal(409, ReasonNoFreeSeat))
	opts := CreateOpts{Cell: Cell{Target: "m1", Runtime: RuntimeCodex}, Case: "L1"}
	_, err := s.Create(context.Background(), opts)
	if _, ok := Skipped(err); !ok {
		t.Fatalf("err = %v, want a skip", err)
	}
	s.RawSeatRefusals = true
	_, err = s.Create(context.Background(), opts)
	var se *StatusError
	if !errors.As(err, &se) || ErrorReasonCode(se.Body) != ReasonNoFreeSeat {
		t.Fatalf("raw err = %v", err)
	}
}

func TestAccountsDecodeKeepsAbsentCountsAbsent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/runtimes/codex/accounts" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"machine":"m1","runtime":"codex","accounts":[
			{"id":"a","state":"ok","default":false},
			{"id":"b","state":"ok","default":true,"seats":2,"seatsFree":0}]}`)
	}))
	t.Cleanup(srv.Close)
	accounts, err := ReadAccounts(context.Background(), NewClient(srv.URL, "t", 0), RuntimeCodex)
	if err != nil {
		t.Fatal(err)
	}
	def, ok := accounts.Default()
	if !ok || def.ID != "b" || def.SeatsFree == nil || *def.SeatsFree != 0 {
		t.Fatalf("default = %+v", def)
	}
	if accounts.Accounts[0].SeatsFree != nil {
		t.Error("an absent count read as a number")
	}
}
