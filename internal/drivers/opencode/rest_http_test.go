package opencode

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/service"
)

// The plan's oracle over HTTP: an opencode message over 64 KiB continues to its
// end through the anchored list reader and the service route (#1019 rework).
func TestTurnsHTTP_RestContinuesCutMessage(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k1")
	wholes := make([]string, 4)
	for prefix := range 4 {
		wholes[prefix] = strings.Repeat("a", prefix) + strings.Repeat("😀", 52_000) + "·end-marker"
		f.addMessage(ref.ID, tAsst(fmt.Sprintf("msg_a%d", prefix+1), 2, int64(3+prefix), tText(wholes[prefix])))
	}

	svc := service.New("testbox")
	if err := svc.RegisterLocalDriver(DefaultRuntime, d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: "t"}))
	t.Cleanup(srv.Close)
	get := func(q string) fleet.TurnsPage {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/machines/testbox/sessions/"+ref.ID+"/turns"+q, nil)
		req.Header.Set("Authorization", "Bearer t")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d: %s", q, resp.StatusCode, body)
		}
		var page fleet.TurnsPage
		if err := json.Unmarshal(body, &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	page := get("")
	if len(page.Turns) != len(wholes) {
		t.Fatalf("first page = %d turns, want %d", len(page.Turns), len(wholes))
	}
	for i, want := range wholes {
		cur := page.Turns[i]
		if !cur.Truncated || cur.Rest == "" {
			t.Fatalf("turn %d first page = %+v", i, cur)
		}
		var got strings.Builder
		got.WriteString(cur.Text)
		for guard := 0; cur.Truncated && guard < 10; guard++ {
			next := get("?rest=" + url.QueryEscape(cur.Rest))
			if len(next.Turns) != 1 || next.Next != "" || next.Pending != nil {
				t.Fatalf("turn %d continuation = %+v", i, next)
			}
			cur = next.Turns[0]
			got.WriteString(cur.Text)
		}
		if got.String() != want {
			t.Fatalf("turn %d stitched %d bytes, want %d", i, got.Len(), len(want))
		}
	}
}

// Through a peer running the real opencode driver, the relay continues a cut
// message to its end (#1019 rework point 10).
func TestTurnsHTTP_RestContinuesCutMessageThroughPeer(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k1")
	whole := strings.Repeat("a", 2) + strings.Repeat("😀", 52_000) + "·peer-tail"
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 3, tText(whole)))
	peer := service.New("peerbox")
	if err := peer.RegisterLocalDriver(DefaultRuntime, d); err != nil {
		t.Fatal(err)
	}
	peerSrv := httptest.NewServer(service.NewMux(peer, service.Config{Token: "t", AllowPeerRelay: true}))
	t.Cleanup(peerSrv.Close)
	home := service.New("homebox")
	if err := home.RegisterPeerDriver("peerbox", remote.New("peerbox", peerSrv.URL,
		remote.WithSelf("homebox"), remote.WithIdentity("t"))); err != nil {
		t.Fatal(err)
	}
	homeSrv := httptest.NewServer(service.NewMux(home, service.Config{Token: "t"}))
	t.Cleanup(homeSrv.Close)
	get := func(q string) fleet.TurnsPage {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, homeSrv.URL+"/v1/machines/peerbox/sessions/"+url.PathEscape(ref.ID)+"/turns"+q, nil)
		req.Header.Set("Authorization", "Bearer t")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d: %s", q, resp.StatusCode, body)
		}
		var page fleet.TurnsPage
		if err := json.Unmarshal(body, &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	page := get("")
	if len(page.Turns) != 1 || !page.Turns[0].Truncated || page.Turns[0].Rest == "" {
		t.Fatalf("first page = %+v", page)
	}
	cur := page.Turns[0]
	var got strings.Builder
	got.WriteString(cur.Text)
	for guard := 0; cur.Truncated && guard < 10; guard++ {
		next := get("?rest=" + url.QueryEscape(cur.Rest))
		if len(next.Turns) != 1 || next.Next != "" {
			t.Fatalf("continuation = %+v", next)
		}
		cur = next.Turns[0]
		got.WriteString(cur.Text)
	}
	if got.String() != whole {
		t.Fatalf("stitched %d bytes, want %d", got.Len(), len(whole))
	}
}
