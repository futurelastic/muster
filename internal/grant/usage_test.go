package grant

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// muster #532: the plan's usage figures. The provider is a server of the test's
// own; what is held to is that a figure is read only with the sign-in's token, that
// every failure is "not available" with a reason that carries no secret, and that
// the read happens on the service's interval and not when something asks.

type fakeAccess struct {
	mu  sync.Mutex
	acc Access
	err error
	n   int
}

func (f *fakeAccess) Access(context.Context) (Access, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	return f.acc, f.err
}

var usageNow = time.Date(2026, 12, 14, 6, 0, 0, 0, time.UTC)

func newPoller(t *testing.T, src UsageSource, h http.HandlerFunc) (*UsagePoller, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewUsagePoller(src, WithUsageEndpoint(srv.URL), WithUsageClock(func() time.Time { return usageNow })), srv
}

const goodUsage = `{
  "plan_type": "plus",
  "rate_limit": {
    "allowed": true, "limit_reached": false,
    "primary_window":   {"used_percent": 37.5, "limit_window_seconds": 18000,  "reset_after_seconds": 3600, "reset_at": 1797242400},
    "secondary_window": {"used_percent": 80,   "limit_window_seconds": 604800, "reset_after_seconds": 100,  "reset_at": 1797800000}
  },
  "additional_rate_limits": [
    {"limit_name": "GPT-5 Codex", "rate_limit": {
      "primary_window": {"used_percent": 5, "limit_window_seconds": 18000, "reset_after_seconds": 60}
    }}
  ],
  "email": "someone@example.com"
}`

func TestUsage_ReadsEveryWindowWithTheSignInsToken(t *testing.T) {
	src := &fakeAccess{acc: Access{Token: "tok-SECRET", AccountID: "acct-1"}}
	var gotAuth, gotAcct string
	p, _ := newPoller(t, src, func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotAcct = r.Header.Get("Authorization"), r.Header.Get("ChatGPT-Account-Id")
		_, _ = w.Write([]byte(goodUsage))
	})
	p.Refresh(context.Background())
	u := p.Usage()
	if !u.Available || u.Reason != "" {
		t.Fatalf("usage = %+v, want available", u)
	}
	if gotAuth != "Bearer tok-SECRET" || gotAcct != "acct-1" {
		t.Fatalf("headers = %q, %q", gotAuth, gotAcct)
	}
	if len(u.Windows) != 3 {
		t.Fatalf("windows = %+v", u.Windows)
	}
	w0, w1, w2 := u.Windows[0], u.Windows[1], u.Windows[2]
	if w0.Window != "5h" || w0.UsedPercent != 37.5 || w0.ResetsAt.Unix() != 1797242400 {
		t.Fatalf("5h = %+v", w0)
	}
	if w1.Window != "weekly" || w1.UsedPercent != 80 {
		t.Fatalf("weekly = %+v", w1)
	}
	// reset_at missing: the reset is the reading's time plus reset_after_seconds.
	if w2.Window != "gpt-5-codex-5h" || !w2.ResetsAt.Equal(usageNow.Add(time.Minute)) {
		t.Fatalf("model window = %+v", w2)
	}
	if !u.FetchedAt.Equal(usageNow) {
		t.Fatalf("fetchedAt = %v", u.FetchedAt)
	}
}

func TestUsage_EveryFailureIsNotAvailableWithAReasonThatHoldsNoSecret(t *testing.T) {
	const secret = "tok-SECRET"
	cases := []struct {
		name string
		src  *fakeAccess
		h    http.HandlerFunc
		want string
	}{
		{"signed out", &fakeAccess{err: ErrSignedOut}, nil, "no ChatGPT sign-in"},
		{"revoked", &fakeAccess{err: &RevokedError{Status: 400, Code: "invalid_grant"}}, nil, "refused the stored sign-in"},
		{"the sign-in cannot be read", &fakeAccess{err: errors.New("disk said " + secret)}, nil, "could not be read"},
		{"HTTP 401", &fakeAccess{acc: Access{Token: secret}}, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":"bad token ` + secret + `"}`))
		}, "HTTP 401"},
		{"HTTP 503", &fakeAccess{acc: Access{Token: secret}}, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }, "HTTP 503"},
		{"an answer that is not JSON", &fakeAccess{acc: Access{Token: secret}}, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html>" + secret))
		}, "not in a shape"},
		{"an answer with no window", &fakeAccess{acc: Access{Token: secret}}, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"limit_window_seconds":18000}}}`))
		}, "not in a shape"},
		{"an answer that moved its fields", &fakeAccess{acc: Access{Token: secret}}, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"limits":[{"pct":10}]}`))
		}, "not in a shape"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.h
			if h == nil {
				h = func(http.ResponseWriter, *http.Request) { t.Error("the provider was asked without a usable sign-in") }
			}
			p, _ := newPoller(t, tc.src, h)
			p.Refresh(context.Background())
			u := p.Usage()
			if u.Available || len(u.Windows) != 0 {
				t.Fatalf("usage = %+v, want not available and no window (never a zero)", u)
			}
			if !strings.Contains(u.Reason, tc.want) {
				t.Fatalf("reason = %q, want it to mention %q", u.Reason, tc.want)
			}
			if strings.Contains(u.Reason, secret) {
				t.Fatalf("the reason carries the secret: %q", u.Reason)
			}
		})
	}
}

func TestUsage_AnUnreachableProviderIsNotAvailable(t *testing.T) {
	src := &fakeAccess{acc: Access{Token: "tok-SECRET"}}
	p, srv := newPoller(t, src, func(http.ResponseWriter, *http.Request) {})
	srv.Close()
	p.Refresh(context.Background())
	if u := p.Usage(); u.Available || !strings.Contains(u.Reason, "could not be reached") || strings.Contains(u.Reason, "tok-SECRET") {
		t.Fatalf("usage = %+v", u)
	}
}

func TestUsage_BeforeTheFirstReadingItSaysSo(t *testing.T) {
	p := NewUsagePoller(&fakeAccess{})
	if u := p.Usage(); u.Available || u.Reason == "" {
		t.Fatalf("usage = %+v", u)
	}
}

func TestUsage_AskingForTheLastReadingStartsNoRequest(t *testing.T) {
	src := &fakeAccess{acc: Access{Token: "tok"}}
	var calls int
	var mu sync.Mutex
	p, _ := newPoller(t, src, func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		_, _ = w.Write([]byte(goodUsage))
	})
	p.Refresh(context.Background())
	for i := 0; i < 50; i++ {
		_ = p.Usage()
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 || src.n != 1 {
		t.Fatalf("provider calls = %d, access reads = %d, want 1 and 1: a client's read must not probe", calls, src.n)
	}
}

func TestUsage_TheLoopReadsOnItsOwnIntervalAndStops(t *testing.T) {
	src := &fakeAccess{acc: Access{Token: "tok"}}
	var mu sync.Mutex
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		_, _ = w.Write([]byte(goodUsage))
	}))
	defer srv.Close()
	p := NewUsagePoller(src, WithUsageEndpoint(srv.URL), WithUsageInterval(20*time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := calls
		mu.Unlock()
		if n >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d reads in 5s", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop with its context")
	}
	if !p.Usage().Available {
		t.Fatal("the last reading was lost")
	}
}

func TestUsage_StoppingWhileAReadIsInFlightKeepsTheLastGoodReading(t *testing.T) {
	src := &fakeAccess{acc: Access{Token: "tok"}}
	// The first read answers at once; the second is held at the server so the
	// test can stop the poller while that read is still in flight.
	held := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var calls int
	p, _ := newPoller(t, src, func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			_, _ = w.Write([]byte(goodUsage))
			return
		}
		close(held)
		<-release
		_, _ = w.Write([]byte(goodUsage))
	})

	p.Refresh(context.Background())
	if !p.Usage().Available {
		t.Fatal("the first read did not land")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.Refresh(ctx) }()
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the second read never reached the server")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Refresh did not return after its context ended")
	}
	close(release)

	if u := p.Usage(); !u.Available {
		t.Fatalf("stopping the read replaced the last good reading: %+v", u)
	}
}

func TestUsage_AFailureDoesNotEraseTheNextGoodReading(t *testing.T) {
	src := &fakeAccess{acc: Access{Token: "tok"}}
	fail := true
	p, _ := newPoller(t, src, func(w http.ResponseWriter, _ *http.Request) {
		if fail {
			w.WriteHeader(500)
			return
		}
		_, _ = w.Write([]byte(goodUsage))
	})
	p.Refresh(context.Background())
	if p.Usage().Available {
		t.Fatal("a 500 read as available")
	}
	fail = false
	p.Refresh(context.Background())
	if !p.Usage().Available {
		t.Fatal("a later good answer did not replace the failure")
	}
}

func TestWindowName(t *testing.T) {
	for secs, want := range map[int64]string{18000: "5h", 604800: "weekly", 86400: "1d", 7200: "2h", 90: "90s", 2592000: "30d"} {
		if got := WindowName(secs); got != want {
			t.Errorf("WindowName(%d) = %q, want %q", secs, got, want)
		}
	}
}
