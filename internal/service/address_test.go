package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// sendDriver is labelDriver plus a Send, so a send addressed by an earlier name
// can be shown to have reached the session rather than refused for want of a
// capability. It is a distinct type rather than a method on labelDriver itself:
// openapi_test.go relies on labelDriver carrying no Send of its own, so that the
// promoted stub.Driver.Send answers 501 for a runtime that cannot deliver.
type sendDriver struct {
	*labelDriver
}

func (d *sendDriver) Send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted}, nil
}

// countingDriver is a driver that reads one session, and counts how many times
// each read path was taken, so a GET can be shown to make one pass (muster
// #876) rather than a listing followed by a state.
type countingDriver struct {
	stub.Driver
	reads  int
	lists  int
	states int
}

func (d *countingDriver) ReadSession(ctx context.Context, req fleet.Request, ref fleet.SessionRef, also []string) (driver.SessionRead, error) {
	d.reads++
	return driver.SessionRead{State: fleet.ObservedState(fleet.StatusDead, "countingDriver fixture", nil)}, nil
}

func (d *countingDriver) List(ctx context.Context, req fleet.Request, filter driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	d.lists++
	return fleet.Collection[fleet.Session]{}, nil
}

func (d *countingDriver) State(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.SessionState, error) {
	d.states++
	return fleet.SessionState{}, fleet.ErrNoSuchSession
}

// Reading a session that is not there is one pass, not a listing and then a
// state (muster #876).
func TestAddress_ReadingAnAbsentSessionMakesOnePass(t *testing.T) {
	svc := New("test-machine")
	d := &countingDriver{Driver: stub.Driver{DeadlineMs: 2000}}
	if err := svc.RegisterLocalDriver("fake", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, tokenCfg()))
	t.Cleanup(srv.Close)

	code, body := labelCall(t, http.MethodGet,
		srv.URL+"/v1/machines/test-machine/sessions/absent", testToken, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET an absent id = %d %s, want 200 with a dead state", code, body)
	}
	if d.reads != 1 || d.lists != 0 || d.states != 0 {
		t.Errorf("read path = reads:%d lists:%d states:%d, want one ReadSession and no listing or state",
			d.reads, d.lists, d.states)
	}
}

// renameLocal renames one of this machine's own sessions through the API, which
// is how a name the session leaves reaches the history store (muster #871).
func renameLocal(t *testing.T, srv *httptest.Server, id, to string) {
	t.Helper()
	code, raw := labelCall(t, http.MethodPost,
		srv.URL+"/v1/machines/test-machine/sessions/"+id+"/rename", testToken,
		map[string]any{"name": to}, nil)
	if code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("rename %s -> %s = %d %s", id, to, code, raw)
	}
}

// A session that was renamed answers to the name it left: a read reaches it, and
// the answer names the id it has now (muster #871).
func TestAddress_AReadReachesASessionByAnEarlierName(t *testing.T) {
	srv := labelServer(t, New("test-machine"), newLabelDriver(), tokenCfg())
	_, raw := create(t, srv, testToken, nil)
	created := decodeSession(t, raw)
	renameLocal(t, srv, created.ID, "now")

	code, body := labelCall(t, http.MethodGet,
		srv.URL+"/v1/machines/test-machine/sessions/"+created.ID, testToken, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET by the earlier name = %d %s", code, body)
	}
	got := decodeSession(t, body)
	if got.ID != "now" {
		t.Errorf("GET by %q answered for %q, want the session's present id %q", created.ID, got.ID, "now")
	}
}

// A send addressed by an earlier name is delivered to the session, not refused
// (muster #871): only the changing verbs refuse.
func TestAddress_ASendReachesASessionByAnEarlierName(t *testing.T) {
	srv := labelServer(t, New("test-machine"), &sendDriver{labelDriver: newLabelDriver()}, tokenCfg())
	_, raw := create(t, srv, testToken, nil)
	created := decodeSession(t, raw)
	renameLocal(t, srv, created.ID, "now")

	code, body := labelCall(t, http.MethodPost,
		srv.URL+"/v1/machines/test-machine/sessions/"+created.ID+"/input", testToken,
		map[string]any{"text": "hello"}, nil)
	if code != http.StatusAccepted && code != http.StatusOK {
		t.Fatalf("send by the earlier name = %d %s", code, body)
	}
}

// A changing verb addressed by an earlier name changes nothing and answers 409
// stale-name, naming the present id (muster #871).
func TestAddress_AChangingVerbRefusesAnEarlierName(t *testing.T) {
	srv := labelServer(t, New("test-machine"), newLabelDriver(), tokenCfg())
	_, raw := create(t, srv, testToken, nil)
	created := decodeSession(t, raw)
	renameLocal(t, srv, created.ID, "now")

	code, body := labelCall(t, http.MethodDelete,
		srv.URL+"/v1/machines/test-machine/sessions/"+created.ID, testToken, nil, nil)
	if code != http.StatusConflict {
		t.Fatalf("DELETE by the earlier name = %d %s, want 409", code, body)
	}
	var wrapper struct {
		Error fleet.Error `json:"error"`
	}
	if err := json.Unmarshal(body, &wrapper); err != nil {
		t.Fatalf("decoding the refusal %s: %v", body, err)
	}
	e := wrapper.Error
	if e.Reason != fleet.ReasonStaleName {
		t.Errorf("reason = %q, want %q", e.Reason, fleet.ReasonStaleName)
	}
	if e.Session == nil || e.Session.ID != "now" {
		t.Errorf("refusal names session %+v, want the present id %q", e.Session, "now")
	}
	// Nothing was changed: the session is still there.
	if _, items, _ := listLocal(t, srv, ""); len(items) != 1 || items[0].ID != "now" {
		t.Errorf("after the refusal the listing is %+v, want the session untouched", items)
	}
}
