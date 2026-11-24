package usage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/clock"
)

// ---- base URL and redirects (review 3) ----

func TestBaseURLValidation(t *testing.T) {
	for in, ok := range map[string]bool{
		"":                         true,
		"https://api.example.com":  true,
		"https://api.example.com/": true,
		"http://127.0.0.1:8080":    true,
		"http://[::1]:8080":        true,
		"http://localhost:9":       true,
		"http://api.example.com":   false,
		"http://10.0.0.1":          false,
		"http://127.0.0.1.evil.io": false,
		"ftp://127.0.0.1":          false,
		"https://user:pw@host":     false,
		"https://":                 false,
		"127.0.0.1:80":             false,
		"://bad":                   false,
	} {
		_, err := baseURL(in)
		if (err == nil) != ok {
			t.Errorf("baseURL(%q) err = %v, want ok=%v", in, err, ok)
		}
	}
	for _, src := range []Source{
		&EndpointSource{BaseURL: "http://api.example.com", Token: tokenFn},
		&HeaderSource{BaseURL: "http://api.example.com", Token: tokenFn},
	} {
		if _, err := src.Read(context.Background(), "a"); !errors.Is(err, ErrBadBaseURL) {
			t.Errorf("%s: %v", src.Name(), err)
		}
	}
}

func TestRedirectNeverFollowedEvenWithInjectedClient(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":1}}`))
	}))
	defer target.Close()
	redir := httptest.NewServer(http.RedirectHandler(target.URL+"/api/oauth/usage", http.StatusFound))
	defer redir.Close()
	following := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	for _, src := range []Source{
		&EndpointSource{BaseURL: redir.URL, Token: tokenFn, HTTP: following},
		&HeaderSource{BaseURL: redir.URL, Token: tokenFn, HTTP: following},
	} {
		if _, err := src.Read(context.Background(), "a"); err == nil {
			t.Errorf("%s: redirect produced a reading", src.Name())
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("redirect target was contacted %d times", hits.Load())
	}
	if following.CheckRedirect == nil || following.CheckRedirect(nil, nil) != nil {
		t.Fatal("caller's client was modified")
	}
}

// ---- reset clamp (review 2, 4) ----

func TestResetsClampedFromEndpointAndHeaders(t *testing.T) {
	far := t0.Add(400 * 24 * time.Hour)
	want := t0.Add(maxResetHorizon)
	e := endpointSrc("", body(`{"five_hour":{"utilization":1,"resets_at":"`+far.Format(time.RFC3339)+`"},
	  "seven_day":{"utilization":2,"resets_at":"`+t0.Add(time.Hour).Format(time.RFC3339)+`"}}`), t)
	u, err := e.Read(context.Background(), "a")
	if err != nil || !u.Windows["5h"].ResetsAt.Equal(want) || !u.Windows["weekly"].ResetsAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("endpoint: %+v %v", u.Windows, err)
	}
	h := headerSrc(t, unified(200, map[string]string{"anthropic-ratelimit-unified-7d-reset": "99999999999"}))
	u, err = h.Read(context.Background(), "a")
	if err != nil || !u.Windows["weekly"].ResetsAt.Equal(want) {
		t.Fatalf("header: %+v %v", u.Windows, err)
	}
}

func TestApplyLimitClampsFarReset(t *testing.T) {
	ev := claude.LimitEvent{RateLimitType: "five_hour", ResetsAt: t0.Add(1000 * 24 * time.Hour)}
	out := ApplyLimit(account.Usage{}, ev, t0)
	if w := out.Windows["5h"]; w.UsedPct != 100 || !w.ResetsAt.Equal(t0.Add(maxResetHorizon)) {
		t.Fatalf("%+v", w)
	}
	clk := clock.NewFake(t0)
	p := newPoller(clk, &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(1)}})
	p.Add("a")
	if err := p.Limit("a", ev); err != nil {
		t.Fatal(err)
	}
	u, _ := p.Get("a")
	if !u.Windows["5h"].ResetsAt.Equal(t0.Add(maxResetHorizon)) {
		t.Fatalf("poller: %+v", u.Windows)
	}
	// the clamped event still expires
	clk.Advance(maxResetHorizon)
	if u, _ := p.Get("a"); u.Windows["5h"].UsedPct != 0 && len(u.Windows) != 0 {
		t.Fatalf("event outlived clamp: %+v", u.Windows)
	}
}

// ---- 429 with headers (review 5) ----

func TestPoller429WithReadingStoresAndBlocks(t *testing.T) {
	clk := clock.NewFake(t0)
	src := srcFunc(func() (account.Usage, error) {
		return account.Usage{
			Windows:   map[string]account.WindowUsage{"5h": {UsedPct: 100, ResetsAt: t0.Add(time.Hour)}},
			FetchedAt: t0, Source: "header",
		}, &RateLimitedError{RetryAfter: time.Minute}
	})
	p := newPoller(clk, src)
	p.Add("a")
	if err := p.Refresh(context.Background(), "a"); err != nil {
		t.Fatalf("a usable reading is a success: %v", err)
	}
	u, st := p.Get("a")
	if u.Windows["5h"].UsedPct != 100 || st.LastError != "rate_limited" {
		t.Fatalf("%+v %+v", u, st)
	}
	block := time.Minute + rateLimitMargin
	if st.BlockedUntil != t0.Add(block) {
		t.Fatalf("blocked until %v", st.BlockedUntil)
	}
	clk.Advance(time.Hour)
	if err := p.Refresh(context.Background(), "a"); err != nil {
		t.Fatal(err) // block over, polls again
	}
	clk.Advance(0)
	// a second poll inside the block is refused
	clk.Advance(time.Minute)
	if err := p.Refresh(context.Background(), "a"); !errors.Is(err, ErrBlocked) {
		t.Fatalf("second refresh inside block: %v", err)
	}
}

// ---- zero sources (review 6) ----

func TestPollerNoSources(t *testing.T) {
	clk := clock.NewFake(t0)
	p := newPoller(clk)
	p.Add("a")
	if err := p.Run(context.Background()); !errors.Is(err, ErrNoSources) {
		t.Fatalf("Run: %v", err)
	}
	if err := p.Refresh(context.Background(), "a"); !errors.Is(err, ErrNoSources) {
		t.Fatalf("Refresh: %v", err)
	}
	p.Tick(context.Background()) // must not panic
	if _, st := p.Get("a"); st.LastAttempt != (time.Time{}) {
		t.Fatalf("%+v", st)
	}
}

// ---- hung sources (review 1) ----

// hang blocks in Read, ignoring ctx, for the given account until released.
type hangSource struct {
	hang    string
	release chan struct{}
	clk     clock.Clock
}

func (h *hangSource) Name() string { return "hang" }
func (h *hangSource) Read(_ context.Context, acct string) (account.Usage, error) {
	if acct == h.hang {
		<-h.release
		return account.Usage{}, errors.New("late")
	}
	return account.Usage{Windows: map[string]account.WindowUsage{"5h": {UsedPct: 9}}, FetchedAt: h.clk.Now(), Source: "hang"}, nil
}

func TestPollerHungSourceDoesNotStallOthers(t *testing.T) {
	old := pollSlack
	pollSlack = 20 * time.Millisecond
	t.Cleanup(func() { pollSlack = old })

	clk := clock.NewFake(t0)
	hs := &hangSource{hang: "stuck", release: make(chan struct{}), clk: clk}
	t.Cleanup(func() { close(hs.release) })
	p := newPoller(clk, hs)
	p.Timeout = 10 * time.Millisecond
	p.Add("stuck")
	p.Add("fine")

	done := make(chan struct{})
	go func() { p.Tick(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Tick waited on a hung source")
	}
	if u, _ := p.Get("fine"); u.Windows["5h"].UsedPct != 9 {
		t.Fatalf("other account not polled: %+v", u)
	}
	_, st := p.Get("stuck")
	if st.InFlight || st.LastError != "timeout" || st.BlockedUntil.IsZero() {
		t.Fatalf("stuck account: %+v", st)
	}
	// Refresh after the backoff is possible again (inflight was cleared).
	clk.Advance(time.Minute)
	if err := p.Refresh(context.Background(), "stuck"); ErrorClass(err) != "timeout" {
		t.Fatalf("second poll: %v", err)
	}
}
