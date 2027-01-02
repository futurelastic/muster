package service

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #935: `marker` was removed from the create body. The create decode is
// lenient, so a body that still carries the key is refused by name — before the
// driver, and before a peer — rather than silently dropping it.

func TestCreateRefusesMarkerKey(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"string icon", `{"cwd":"/work","runtime":"fake","marker":"💬"}`},
		{"empty string", `{"cwd":"/work","runtime":"fake","marker":""}`},
		{"null", `{"cwd":"/work","runtime":"fake","marker":null}`},
		{"capitalised key", `{"cwd":"/work","runtime":"fake","Marker":"💬"}`},
	}

	for _, tc := range cases {
		t.Run("local/"+tc.name, func(t *testing.T) {
			d := newLabelDriver()
			srv := labelServer(t, New("test-machine"), d, tokenCfg())
			code, raw := labelCall(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", testToken,
				json.RawMessage(tc.raw), map[string]string{"Idempotency-Key": "mk-local-" + tc.name})
			if code != http.StatusBadRequest {
				t.Fatalf("create = %d %s, want 400", code, raw)
			}
			var env fleet.ErrorEnvelope
			if err := json.Unmarshal(raw, &env); err != nil {
				t.Fatalf("decoding error %s: %v", raw, err)
			}
			if env.Error.Kind != fleet.ErrorInvalid || !strings.Contains(env.Error.Message, "end of `name`") {
				t.Errorf("error = %+v, want invalid naming the end of `name`", env.Error)
			}
			if d.n != 0 {
				t.Errorf("a refused create reached the driver %d time(s)", d.n)
			}
		})

		t.Run("relayed/"+tc.name, func(t *testing.T) {
			peer := newRecordingPeer(t,
				peerRuntimeRow("peerbox", "fake", weakCaps(), nil),
			)
			srv := relayCreateServer(t, peer)
			code, raw := relayCreate(t, srv, "mk-relay-"+tc.name, tc.raw)
			if code != http.StatusBadRequest {
				t.Fatalf("relayed create = %d %s, want 400", code, raw)
			}
			var env fleet.ErrorEnvelope
			if err := json.Unmarshal([]byte(raw), &env); err != nil {
				t.Fatalf("decoding error %s: %v", raw, err)
			}
			if env.Error.Kind != fleet.ErrorInvalid || !strings.Contains(env.Error.Message, "end of `name`") {
				t.Errorf("error = %+v, want invalid naming the end of `name`", env.Error)
			}
			if got := peer.created(); len(got) != 0 {
				t.Errorf("a refused create reached the peer: %+v", got)
			}
		})
	}

	t.Run("without the key", func(t *testing.T) {
		d := newLabelDriver()
		srv := labelServer(t, New("test-machine"), d, tokenCfg())
		code, raw := labelCall(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", testToken,
			json.RawMessage(`{"cwd":"/work","runtime":"fake","name":"release📋"}`),
			map[string]string{"Idempotency-Key": "mk-none"})
		if code != http.StatusCreated {
			t.Fatalf("create = %d %s, want 201", code, raw)
		}
		if d.n != 1 {
			t.Errorf("driver called %d time(s), want 1", d.n)
		}
	})
}
