package service

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/drivers/remote"
)

// muster #871, the peer half: a session on one machine is addressed through a
// second machine by a name it held earlier in its open run. The relaying
// machine resolves nothing itself — it forwards the caller's string — and the
// owning machine's answer carries the present id and the previous names.
//
// The single-session GET is the route that returns the names in its body, so it
// is the one route that suppresses the Fleet-Name-Moved header (muster #871
// §6); the body is what a caller reads here.

// peerDo performs one request against a rig's server and returns the response
// and its body, leaving the caller to read headers and status.
func peerDo(t *testing.T, method, u, token string, body any) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, u, r)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Idempotency-Key", "oldname-peer-871")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

// A session renamed on its owner is reachable by its earlier name through a
// peer: the relay forwards the caller's string, the owner resolves it to the
// present id, and the answer names the session that is now there — before and
// after the owner restarts (muster #871).
func TestOldName_ThroughAPeer(t *testing.T) {
	t.Run("live", func(t *testing.T) { oldNameThroughPeer(t, false) })
	t.Run("after restart", func(t *testing.T) { oldNameThroughPeer(t, true) })
}

func oldNameThroughPeer(t *testing.T, restart bool) {
	t.Helper()
	r := newPeerRig(t, []Grant{GrantRead, GrantRename, GrantSend}, remote.WithIdentity("one-token"))

	// The present name carries a character that percent-encoding changes
	// (`plan 💬` -> `plan%20%F0%9F%92%AC`): a relay that encoded the owner's
	// already-encoded value again would double-encode, so a bare ASCII name
	// could not tell the two apart (muster #871, rework 2).
	const present = "plan 💬"

	// Rename the peer's session s9 -> present on its own machine, so the
	// owner's history records s9 as an earlier name of the run now called
	// present.
	resp, raw := peerDo(t, http.MethodPost, r.twoSrv.URL+"/v1/machines/two/sessions/s9/rename", "one-token",
		map[string]any{"name": present})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("rename on the peer = %d %s", resp.StatusCode, raw)
	}

	if restart {
		r.restartTwo(t, present)
	}

	// Address the session from the other machine by the name it left.
	before := r.log.count()
	resp, raw = peerDo(t, http.MethodGet, r.oneSrv.URL+"/v1/machines/two/sessions/s9", testToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read by the earlier name through a peer = %d %s", resp.StatusCode, raw)
	}
	got := decodeSession(t, raw)
	if got.ID != present {
		t.Fatalf("read by the earlier name answered id %q, want the present id %q", got.ID, present)
	}
	if !containsString(got.PreviousNames, "s9") {
		t.Fatalf("the answer's previousNames = %v, want it to include %q", got.PreviousNames, "s9")
	}
	// One pass (muster #876, the relayed row): the relaying machine makes
	// exactly one *session* call to the peer — the single-session GET carrying
	// the caller's own string — and never lists the peer to resolve the row
	// here. A sibling health probe is not a session call and is not counted.
	sent := r.log.since(before)
	sessionCalls := 0
	for _, rr := range sent {
		if !strings.Contains(rr.path, "/sessions") {
			continue
		}
		sessionCalls++
		if rr.method != http.MethodGet || !strings.HasSuffix(rr.path, "/sessions/s9") {
			t.Fatalf("the relay's session call was %s %s, want a single-session GET carrying the caller's string",
				rr.method, rr.path)
		}
	}
	if sessionCalls != 1 {
		t.Fatalf("the relay made %d session calls to the peer, want one: %v", sessionCalls, sent)
	}

	// A send by the earlier name carries the present name in the header, relayed
	// back from the owner.
	resp, raw = peerDo(t, http.MethodPost, r.oneSrv.URL+"/v1/machines/two/sessions/s9/input", testToken,
		map[string]any{"text": "hello"})
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send by the earlier name through a peer = %d %s", resp.StatusCode, raw)
	}
	moved := resp.Header.Get("Fleet-Name-Moved")
	if moved == "" {
		t.Fatalf("send by the earlier name through a peer carried no Fleet-Name-Moved header")
	}
	// One decode must recover the name: a relay that re-encoded the owner's
	// value would leave `plan%20%F0%9F%92%AC` here, not the name.
	name, err := url.PathUnescape(moved)
	if err != nil || name != present {
		t.Fatalf("Fleet-Name-Moved %q decodes to %q, want %q (double-encoded by the relay?)", moved, name, present)
	}
}

// An address that names no live session on the owner is `not_found`, the same
// answer an unknown id gets — an older peer and a name that has ended both
// land here.
func TestOldName_ThroughAPeerUnknownIsNotFound(t *testing.T) {
	r := newPeerRig(t, []Grant{GrantRead}, remote.WithIdentity("one-token"))

	resp, raw := peerDo(t, http.MethodGet, r.oneSrv.URL+"/v1/machines/two/sessions/no-such-name", testToken, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("an unknown name through a peer = %d %s, want 404", resp.StatusCode, raw)
	}
}

// An older peer, which never recorded the name the session left, holds the
// session under its present id and answers `not_found` for the earlier name —
// the same answer it gives any unknown string (muster #871).
func TestOldName_OlderPeer(t *testing.T) {
	r := newPeerRig(t, []Grant{GrantRead}, remote.WithIdentity("one-token"))

	// The peer holds the session under "b" and knows nothing of "s9": what an
	// owner that never wrote the history looks like.
	r.restartTwo(t, "b")

	resp, raw := peerDo(t, http.MethodGet, r.oneSrv.URL+"/v1/machines/two/sessions/s9", testToken, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("an earlier name an older peer never learned = %d %s, want 404", resp.StatusCode, raw)
	}
}

// containsString reports whether ss holds want.
func containsString(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}
