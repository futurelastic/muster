package service

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/state"
)

// muster #795: what the service keeps about the account a session was bound to.
// The binding itself is the driver's; these fixtures answer it as one does.

func accountResume(t *testing.T, d *carryDriverImpl, code int, raw string, sess fleet.Session, want string) {
	t.Helper()
	if code != http.StatusCreated {
		t.Fatalf("resume = %d %s", code, raw)
	}
	if spec := d.last(); spec.Account != want || spec.KeepUnboundAccount {
		t.Errorf("driver got account %q, keepUnbound %v; want %q", spec.Account, spec.KeepUnboundAccount, want)
	}
	if sess.Account != want || sess.Carried == nil || sess.Carried.Account != want {
		t.Errorf("answer = account %q, carried %+v; want %q", sess.Account, sess.Carried, want)
	}
}

func TestResumeCarriesTheAccount(t *testing.T) {
	for name, first := range map[string]struct{ body, def string }{
		"named":            {body: `,"account":"work"`},
		"a chosen default": {def: "work"},
	} {
		t.Run(name, func(t *testing.T) {
			_, d, srv := carryServer(t, nil)
			d.def = first.def
			if code, _, raw := carryCreate(t, srv, testToken, "k1", fmt.Sprintf(
				`{"runtime":"stub","cwd":"/w","conversationId":%q%s}`, convAuto, first.body)); code != 201 {
				t.Fatalf("first create = %d %s", code, raw)
			}
			// A default chosen since does not move it.
			d.def = "other"
			for _, key := range []string{"k2", "k3"} {
				code, sess, raw := carryCreate(t, srv, testToken, key, resumeBody(convAuto, ""))
				accountResume(t, d, code, raw, sess, "work")
			}

			calls := len(d.specs)
			code, _, raw := carryCreate(t, srv, testToken, "k4", resumeBody(convAuto, `,"account":"other"`))
			if code != http.StatusConflict || !strings.Contains(raw, fleet.ReasonAccountBound) || len(d.specs) != calls {
				t.Errorf("resume on another account = %d %s (driver calls %d→%d)", code, raw, calls, len(d.specs))
			}
		})
	}
}

func TestResumeOfAnUnboundConversationIgnoresALaterDefault(t *testing.T) {
	_, d, srv := carryServer(t, nil)
	if code, _, raw := carryCreate(t, srv, testToken, "k1", fmt.Sprintf(
		`{"runtime":"stub","cwd":"/w","conversationId":%q}`, convAuto)); code != 201 {
		t.Fatalf("first create = %d %s", code, raw)
	}
	d.def = "other"
	code, sess, raw := carryCreate(t, srv, testToken, "k2", resumeBody(convAuto, ""))
	if code != 201 || !d.last().KeepUnboundAccount || sess.Account != "" || (sess.Carried != nil && sess.Carried.Account != "") {
		t.Errorf("resume = %d %s, spec %+v", code, raw, d.last())
	}
	// A conversation this service holds nothing on is a new create.
	code, sess, raw = carryCreate(t, srv, testToken, "k3", resumeBody(convOuter, ""))
	if code != 201 || d.last().KeepUnboundAccount || sess.Account != "other" {
		t.Errorf("resume of an unknown conversation = %d %s, spec %+v", code, raw, d.last())
	}
}

func TestTheClosedRecordKeepsTheAccountOverARestart(t *testing.T) {
	dir := t.TempDir()
	open := func() *Service {
		st, err := state.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		svc, err := NewWithState("testbox", st)
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}
	svc := open()
	started := fleet.Timestamp(time.Now().Add(-time.Minute))
	live := fleet.Session{SessionRef: fleet.SessionRef{Machine: "testbox", ID: "s1"}, StartedAt: &started, Account: "work"}
	svc.history.created("stub", live, createdFacts{launch: &launchFacts{Account: "work", Conversation: convAuto}})
	svc.history.closedByRequest("stub", "s1", time.Now())

	again := open()
	if rec, ok := again.history.launchFor("stub", convAuto); !ok || rec.Account != "work" {
		t.Errorf("launch record = %+v, %v", rec, ok)
	}
	closedAccount := func(h *historyStore) string {
		t.Helper()
		h.mu.Lock()
		defer h.mu.Unlock()
		if len(h.closed) != 1 {
			t.Fatalf("closed = %+v, want one record", h.closed)
		}
		return h.closed[0].Account
	}
	if got := closedAccount(again.history); got != "work" {
		t.Errorf("closed record account = %q", got)
	}

	// The record rebuilt when a closed session turns out to be running, after the
	// kept copy has aged out, still says it.
	again.history.now = func() time.Time { return time.Now().Add(2 * endedRetention) }
	seen := live
	seen.Account = ""
	again.history.observe("stub", []fleet.Session{seen}, false, again.history.now(), nil)
	again.history.closedByRequest("stub", "s1", again.history.now())
	if got := closedAccount(again.history); got != "work" {
		t.Errorf("rebuilt record account = %q", got)
	}
}

func TestOneAuditLinePerBind(t *testing.T) {
	_, d, srv := carryServer(t, nil)
	var logged bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(old) })

	create := func(key, extra string) {
		t.Helper()
		if code, _, raw := carryCreate(t, srv, testToken, key, `{"runtime":"stub","cwd":"/w"`+extra+`}`); code != 201 {
			t.Fatalf("create = %d %s", code, raw)
		}
	}
	lines := func() (out []string) {
		for _, l := range strings.Split(logged.String(), "\n") {
			if strings.Contains(l, "action=bind-account") {
				out = append(out, l)
			}
		}
		return out
	}

	create("k1", "")
	if got := lines(); len(got) != 0 {
		t.Errorf("a session bound to none wrote %q", got)
	}
	create("k2", `,"account":"work"`)
	got := lines()
	if len(got) != 1 || !strings.Contains(got[0], "account=c-work") || !strings.Contains(got[0], "actor=") ||
		!strings.Contains(got[0], "target=testbox/created-2") {
		t.Errorf("bind lines = %q", got)
	}
	d.replayed = true
	create("k2", `,"account":"work"`)
	if got := lines(); len(got) != 1 {
		t.Errorf("a repeat wrote another bind line: %q", got)
	}
}

// The account is part of what a create asks for, so a key used again with
// another one is a second request under it (#758), not a repeat.
func TestAnotherAccountUnderTheSameKeyIsAnotherRequest(t *testing.T) {
	digest := func(account string) string {
		t.Helper()
		d, err := createBodyDigest(createSessionBody{Cwd: "/w", Account: account})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if digest("work") == digest("other") || digest("work") == digest("") || digest("work") != digest("work") {
		t.Error("the account does not take part in the body digest")
	}
}

func TestHealthSaysACreateMayNameAnAccount(t *testing.T) {
	_, _, srv := carryServer(t, nil)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/health", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), `"supportsAccount":true`) {
		t.Errorf("health = %s", raw)
	}
}

func TestRelaunch_KeepsTheAccount(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.create("bound", `"account":"work"`)
	r.create("unbound", "")
	r.d.reset()

	run := r.finish(r.start(`{}`).ID)
	specs := r.d.createdSpecs()
	if len(specs) != 2 {
		t.Fatalf("creates = %+v, run %+v", specs, run)
	}
	for _, c := range specs {
		want, unbound := "work", false
		if c.spec.Name == "unbound" {
			want, unbound = "", true
		}
		if c.spec.Account != want || c.spec.KeepUnboundAccount != unbound {
			t.Errorf("%s: account %q, keepUnbound %v", c.spec.Name, c.spec.Account, c.spec.KeepUnboundAccount)
		}
	}
	if got := r.d.sessions["bound"].s.Account; got != "work" {
		t.Errorf("the relaunched session reports %q", got)
	}
}

// An account that can no longer be used is found before the close.
func TestRelaunch_AMissingAccountClosesNothing(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.create("bound", `"account":"work"`)
	r.d.reset()
	r.d.checkAccount = func(spec fleet.SessionSpec) error {
		if spec.Account == "work" {
			return &fleet.Error{Kind: fleet.ErrorInvalid, Reason: fleet.ReasonAccountUnknown, Message: "gone"}
		}
		return nil
	}

	run := r.finish(r.start(`{}`).ID)
	row := rowOf(t, run, "bound")
	if row.Reason != fleet.RelaunchCreateRefused || len(r.d.closedNames()) != 0 || !slices.Contains(r.d.names(), "bound") {
		t.Errorf("row = %+v, closed %v", row, r.d.closedNames())
	}
}
