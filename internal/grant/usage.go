package grant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// The subscription plan's usage figures (muster #532).
//
// What is read, and where it is held. The one credential used is the access token
// and account id this package's own Refresher already owns and renews for the
// sessions; no secret is read from anywhere else, and the engine's own login is
// never touched. The token goes out in one request header to the provider's usage
// endpoint, over TLS, and is not stored here. What is kept is the figures: a
// percentage and a reset time per window. No token, no header and no raw answer is
// kept, logged or returned, and an error names a status or a shape, never a body.
//
// The endpoint is the provider's own, undocumented, and moves without notice, so
// every way the read can fail (no sign-in, a refused token, an unreachable
// provider, an answer in a shape this does not know) is a Usage that says it is
// not available and why. It is never an error to a client and never a zero.
//
// The read is on a fixed interval of the service's own (UsageInterval). A client's
// request only returns the last result; it starts nothing.

// UsageEndpoint is the provider's plan-usage endpoint for a ChatGPT sign-in.
const UsageEndpoint = "https://chatgpt.com/backend-api/wham/usage"

// UsageInterval is how often the figures are read: minutes, not seconds. A plan's
// windows are hours and days long, and a figure a few minutes old is the same
// figure; a shorter interval would only cost the provider's patience.
const UsageInterval = 5 * time.Minute

// usageTimeout bounds one read so a hung provider cannot hold the loop.
const usageTimeout = 15 * time.Second

// usageBodyLimit bounds how much of an answer is read.
const usageBodyLimit = 1 << 20

// UsageWindow is one usage window of the plan.
type UsageWindow struct {
	// Window is "5h", "weekly", or "<model>-<window>"; open on read.
	Window      string
	UsedPercent float64
	ResetsAt    time.Time
}

// Usage is the last read of the plan's figures. Available is true only when
// Windows holds a reading; otherwise Reason says why not, in a sentence that names
// no token, path or provider body.
type Usage struct {
	Available bool
	Reason    string
	Windows   []UsageWindow
	FetchedAt time.Time
}

// UsageSource is what the poller needs of the sign-in: the current access token.
// *Refresher is one.
type UsageSource interface {
	Access(ctx context.Context) (Access, error)
}

// UsagePoller reads the plan's usage figures on UsageInterval and keeps the last.
type UsagePoller struct {
	src      UsageSource
	endpoint string
	http     *http.Client
	interval time.Duration
	now      func() time.Time
	logf     func(format string, args ...any)
	cur      atomic.Pointer[Usage]
	// lastLogged is the last reason logged, so a provider that keeps failing the
	// same way is one line, not one per interval.
	lastLogged atomic.Pointer[string]
}

// UsageOption adjusts a UsagePoller.
type UsageOption func(*UsagePoller)

// WithUsageEndpoint points the poller at another endpoint; a test's server.
func WithUsageEndpoint(url string) UsageOption { return func(p *UsagePoller) { p.endpoint = url } }

// WithUsageHTTP replaces the HTTP client.
func WithUsageHTTP(c *http.Client) UsageOption { return func(p *UsagePoller) { p.http = c } }

// WithUsageInterval replaces UsageInterval; a test's.
func WithUsageInterval(d time.Duration) UsageOption { return func(p *UsagePoller) { p.interval = d } }

// WithUsageClock replaces the clock.
func WithUsageClock(now func() time.Time) UsageOption { return func(p *UsagePoller) { p.now = now } }

// WithUsageLogf sets where one line about a failing read goes.
func WithUsageLogf(f func(format string, args ...any)) UsageOption {
	return func(p *UsagePoller) { p.logf = f }
}

// NewUsagePoller returns a poller over src. It reads nothing until Run.
func NewUsagePoller(src UsageSource, opts ...UsageOption) *UsagePoller {
	p := &UsagePoller{
		src:      src,
		endpoint: UsageEndpoint,
		http:     &http.Client{Timeout: usageTimeout},
		interval: UsageInterval,
		now:      time.Now,
		logf:     func(string, ...any) {},
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

// Usage is the last read. Before the first read finishes it says so. It makes no
// request and takes no lock a read holds.
func (p *UsagePoller) Usage() Usage {
	if u := p.cur.Load(); u != nil {
		return cloneUsage(*u)
	}
	return Usage{Reason: "the plan's usage has not been read yet"}
}

func cloneUsage(u Usage) Usage {
	u.Windows = append([]UsageWindow(nil), u.Windows...)
	return u
}

// Run reads at once and then every interval until ctx ends.
func (p *UsagePoller) Run(ctx context.Context) {
	for {
		p.Refresh(ctx)
		t := time.NewTimer(p.interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// Refresh does one read and stores its result. Only the loop and a test call it.
func (p *UsagePoller) Refresh(ctx context.Context) {
	u := p.read(ctx)
	// A read cancelled by ctx ending is not a provider failure: the loop was
	// stopped, so its result must not replace the last good reading nor log a
	// failure that did not happen. A read that hit its own usageTimeout is on a
	// child context, so ctx.Err() stays nil and that failure is still stored.
	if ctx.Err() != nil {
		return
	}
	p.cur.Store(&u)
	if u.Available {
		p.lastLogged.Store(nil)
		return
	}
	if prev := p.lastLogged.Load(); prev == nil || *prev != u.Reason {
		r := u.Reason
		p.lastLogged.Store(&r)
		p.logf("plan usage: %s", u.Reason)
	}
}

func (p *UsagePoller) read(ctx context.Context) Usage {
	at := p.now()
	none := func(reason string) Usage { return Usage{Reason: reason, FetchedAt: at} }
	acc, err := p.src.Access(ctx)
	if err != nil {
		var rev *RevokedError
		switch {
		case errors.Is(err, ErrSignedOut):
			return none("no ChatGPT sign-in is stored on this machine")
		case errors.As(err, &rev):
			return none("the provider refused the stored sign-in")
		}
		return none("the sign-in could not be read")
	}
	rctx, cancel := context.WithTimeout(ctx, usageTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, p.endpoint, nil)
	if err != nil {
		return none("the usage request could not be built")
	}
	req.Header.Set("Authorization", "Bearer "+acc.Token)
	if acc.AccountID != "" {
		req.Header.Set("ChatGPT-Account-Id", acc.AccountID)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := p.http.Do(req)
	if err != nil {
		// err's text carries the URL and no header; still, name only the class.
		return none("the provider's usage endpoint could not be reached")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, usageBodyLimit))
		return none(fmt.Sprintf("the provider's usage endpoint answered HTTP %d", resp.StatusCode))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, usageBodyLimit))
	if err != nil {
		return none("the provider's usage answer could not be read")
	}
	windows, ok := parseUsage(raw, at)
	if !ok {
		return none("the provider's usage answer is not in a shape this service reads")
	}
	return Usage{Available: true, Windows: windows, FetchedAt: at}
}

// The provider's answer, narrowed to what is read: a primary and a secondary
// window under rate_limit, and further named limits (a model's) under
// additional_rate_limits. Anything else in the body is ignored.
type usageWindowWire struct {
	UsedPercent        *float64 `json:"used_percent"`
	LimitWindowSeconds int64    `json:"limit_window_seconds"`
	ResetAt            int64    `json:"reset_at"`
	ResetAfterSeconds  *int64   `json:"reset_after_seconds"`
}

type usageLimitWire struct {
	Primary   *usageWindowWire `json:"primary_window"`
	Secondary *usageWindowWire `json:"secondary_window"`
}

type usageWire struct {
	RateLimit  *usageLimitWire `json:"rate_limit"`
	Additional []struct {
		LimitName string          `json:"limit_name"`
		RateLimit *usageLimitWire `json:"rate_limit"`
	} `json:"additional_rate_limits"`
}

// parseUsage reads the windows out of the provider's answer. It is false when no
// window with a percentage and a reset time was found: an answer in another shape
// is "not available", never a partial or zero figure.
func parseUsage(raw []byte, now time.Time) ([]UsageWindow, bool) {
	var w usageWire
	if json.Unmarshal(raw, &w) != nil {
		return nil, false
	}
	var out []UsageWindow
	add := func(prefix string, l *usageLimitWire) {
		if l == nil {
			return
		}
		for _, x := range []*usageWindowWire{l.Primary, l.Secondary} {
			if uw, ok := x.window(prefix, now); ok {
				out = append(out, uw)
			}
		}
	}
	add("", w.RateLimit)
	for _, a := range w.Additional {
		add(Slug(a.LimitName), a.RateLimit)
	}
	return out, len(out) > 0
}

func (x *usageWindowWire) window(prefix string, now time.Time) (UsageWindow, bool) {
	if x == nil || x.UsedPercent == nil || x.LimitWindowSeconds <= 0 {
		return UsageWindow{}, false
	}
	pct := *x.UsedPercent
	if math.IsNaN(pct) || math.IsInf(pct, 0) || pct < 0 {
		return UsageWindow{}, false
	}
	var resets time.Time
	switch {
	case x.ResetAt > 0:
		resets = time.Unix(x.ResetAt, 0).UTC()
	case x.ResetAfterSeconds != nil && *x.ResetAfterSeconds >= 0:
		resets = now.Add(time.Duration(*x.ResetAfterSeconds) * time.Second).UTC()
	default:
		return UsageWindow{}, false
	}
	name := WindowName(x.LimitWindowSeconds)
	if prefix != "" {
		name = prefix + "-" + name
	}
	return UsageWindow{Window: name, UsedPercent: pct, ResetsAt: resets.Truncate(time.Second)}, true
}

// WindowName is the wire name of a window of the given length: "5h" and "weekly"
// are the two a plan has today; any other length reads as its hours or seconds.
func WindowName(seconds int64) string {
	switch {
	case seconds == 5*3600:
		return "5h"
	case seconds == 7*24*3600:
		return "weekly"
	case seconds%86400 == 0:
		return fmt.Sprintf("%dd", seconds/86400)
	case seconds%3600 == 0:
		return fmt.Sprintf("%dh", seconds/3600)
	}
	return fmt.Sprintf("%ds", seconds)
}

// Slug lower-cases a limit's name into the characters a window name may hold.
func Slug(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}
