package acp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/service"
)

// The routes, through a real service with the real driver and the stand-in agent.

type client struct {
	t   *testing.T
	url string
	n   int
}

func serve(t *testing.T, cfg Config) *client {
	t.Helper()
	svc := service.New(cfg.Machine)
	var mux atomic.Pointer[http.Handler]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*mux.Load()).ServeHTTP(w, r) }))
	early := svc.StartupHandler()
	mux.Store(&early)
	var built *Driver
	stop := svc.StartOptionalRuntime(context.Background(), service.OptionalRuntime{Runtime: cfg.Runtime, DeadlineMs: DefaultDeadlineMs,
		Build: func(context.Context, int) (driver.Driver, error) {
			d, err := New(cfg)
			if err != nil {
				return nil, err
			}
			built = d
			return d, nil
		}})
	all := http.Handler(service.NewMux(svc, service.Config{Principals: []service.Principal{
		{Name: "ops", Token: "tok-ops", Grants: []service.Grant{service.GrantRead, service.GrantCreate, service.GrantSend, service.GrantClose, service.GrantInterrupt, service.GrantRecord,
			service.GrantModel, service.GrantEffort}},
	}}))
	mux.Store(&all)
	t.Cleanup(func() {
		srv.Close()
		stop()
		if built != nil {
			for _, s := range sessions(t, built) {
				_, _ = built.Close(context.Background(), fleet.Request{}, s.SessionRef)
			}
			_ = built.Shutdown()
		}
	})
	return &client{t: t, url: srv.URL}
}

func (c *client) call(method, path, body string, want int, into any) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.url+path, strings.NewReader(body))
	must(c.t, err)
	c.n++
	req.Header.Set("Authorization", "Bearer tok-ops")
	req.Header.Set("Content-Type", "application/json")
	if strings.HasSuffix(path, "/sessions") {
		req.Header.Set("Idempotency-Key", "k-"+strconv.Itoa(c.n))
	}
	resp, err := http.DefaultClient.Do(req)
	must(c.t, err)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		c.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
	}
	if into != nil {
		must(c.t, json.Unmarshal(raw, into))
	}
}

// ADR 588: a second message to a working session is held by the service, and
// written after the turn.
func TestHTTP_SecondSendIsDeferredThenAnswered(t *testing.T) {
	r, cfg := sessionRig(t)
	c := serve(t, cfg)
	var made fleet.Session
	c.call("POST", "/v1/machines/testbox/sessions", `{"runtime":"agent","cwd":`+strconv.Quote(t.TempDir())+`}`, 201, &made)
	at := "/v1/machines/testbox/sessions/" + made.ID

	var first, second fleet.DeliveryReceipt
	c.call("POST", at+"/input", `{"text":"WAIT one","submit":true}`, 200, &first)
	c.call("POST", at+"/input", `{"text":"two","submit":true}`, 200, &second)
	if first.Outcome != fleet.OutcomeQueued || second.Outcome != fleet.OutcomeDeferred || second.HoldID == "" {
		t.Fatalf("the sends answered %+v and %+v", first, second)
	}
	r.waitPrompts(1)
	if got := r.prompts(); len(got) != 1 {
		t.Fatalf("the agent was given %q during the turn", got)
	}
	r.release("one")
	eventually(t, "the held message is written", func() bool { return len(r.prompts()) == 2 })
	if got := r.prompts(); !slices.ContainsFunc(got[1:], func(p string) bool { return strings.HasSuffix(p, "two") }) {
		t.Errorf("the agent was given %q", got)
	}
	eventually(t, "it is answered and the hold is gone", func() bool {
		var one fleet.Session
		c.call("GET", at, "", 200, &one)
		var holds struct {
			Holds []json.RawMessage `json:"holds"`
		}
		c.call("GET", at+"/holds", "", 200, &holds)
		return one.State.Status == fleet.StatusIdle && len(holds.Holds) == 0
	})
	r.onePromptAtATime()
}

// muster #895: both routes serve a session of this runtime, and the record names
// who sent what the service delivered.
func TestHTTP_TheRecordAndTheTurns(t *testing.T) {
	_, cfg := sessionRig(t)
	c := serve(t, cfg)
	var made fleet.Session
	c.call("POST", "/v1/machines/testbox/sessions", `{"runtime":"agent","cwd":`+strconv.Quote(t.TempDir())+`}`, 201, &made)
	at := "/v1/machines/testbox/sessions/" + made.ID
	var receipt fleet.DeliveryReceipt
	c.call("POST", at+"/input", `{"text":"SPEAK","submit":true}`, 200, &receipt)
	var record fleet.RecordPage
	eventually(t, "the turn is in the record", func() bool {
		c.call("GET", at+"/record?limit=100", "", 200, &record)
		return len(record.Messages) == len(spoken)
	})
	const label = "[from: ops · testbox]"
	equal(t, "the record", entries(record), append([]string{"user text " + label + "\nSPEAK"}, spoken[1:]...))
	// The label line stays only where the service knows who it delivered for.
	if m := record.Messages[0]; m.Sender == nil || m.LabelLine != label || m.Delivery != "" {
		t.Errorf("the message is %+v", m)
	}
	var turns fleet.TurnsPage
	c.call("GET", at+"/turns", "", 200, &turns)
	if len(turns.Turns) != 2 || turns.Turns[0].Text != "Hello there." || turns.Turns[1].Text != "done" {
		t.Errorf("the turns are %+v", turns)
	}
}
