package remote

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #795: a create naming an account across a federation hop. A peer that
// predates the field would drop it and start the session on another account, so
// it is never handed such a create.

func TestCreateRefusesAnAccountToAPeerThatWouldDropIt(t *testing.T) {
	var carries atomic.Bool
	var creates atomic.Int32
	var lastBody atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/health":
			h := map[string]any{"build": fleet.Build{}, "maxInputBytes": 1024}
			if carries.Load() {
				h["supportsAccount"] = true
			}
			_ = json.NewEncoder(w).Encode(h)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions"):
			creates.Add(1)
			raw, _ := io.ReadAll(r.Body)
			lastBody.Store(string(raw))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(fleet.Session{
				SessionRef: fleet.SessionRef{Machine: "peerbox", ID: "s1"},
				State:      fleet.ObservedState(fleet.StatusIdle, "fixture", nil),
				Account:    "work",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	d := New("peerbox", srv.URL)
	n := 0
	create := func(account string) (fleet.Session, error) {
		n++
		return d.Create(context.Background(), caller, "k"+strings.Repeat("x", n),
			fleet.SessionSpec{Machine: "peerbox", Cwd: "/work/x", Account: account})
	}
	refused := func(when string) {
		t.Helper()
		before := creates.Load()
		_, err := create("work")
		var fe *fleet.Error
		if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
			t.Errorf("%s: err = %v, want unsupported", when, err)
		}
		if creates.Load() != before {
			t.Errorf("%s: the peer was handed the create", when)
		}
	}

	refused("an older peer")
	// A create that names none is relayed as before.
	if _, err := create(""); err != nil {
		t.Fatal(err)
	}
	if body, _ := lastBody.Load().(string); strings.Contains(body, `"account"`) {
		t.Errorf("a create naming no account sent the field: %s", body)
	}
	carries.Store(true)
	sess, err := create("work")
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := lastBody.Load().(string); !strings.Contains(body, `"account":"work"`) || sess.Account != "work" {
		t.Errorf("body = %s, account = %q", body, sess.Account)
	}
	// A yes is not remembered: the peer may have been moved back.
	carries.Store(false)
	refused("a peer moved back to an older build")
}
