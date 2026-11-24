package usage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testToken = "sk-ant-oat-TESTSECRET0123456789"

var t0 = time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)

func fixedNow() time.Time { return t0 }

func tokenFn(string) (string, error) { return testToken, nil }

// strictServer answers h but first fails the test when the request carries
// anything but the expected headers.
func strictServer(t *testing.T, method, path string, wantHeaders []string, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	allowed := map[string]bool{"Accept-Encoding": true, "Content-Length": true}
	for _, k := range wantHeaders {
		allowed[http.CanonicalHeaderKey(k)] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method || r.URL.Path != path {
			t.Errorf("request %s %s, want %s %s", r.Method, r.URL.Path, method, path)
		}
		for k := range r.Header {
			if !allowed[k] {
				t.Errorf("unexpected request header %q", k)
			}
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
			t.Errorf("Authorization header wrong")
		}
		if r.Header.Get("anthropic-beta") != "oauth-2025-04-20" {
			t.Errorf("anthropic-beta = %q", r.Header.Get("anthropic-beta"))
		}
		if r.Header.Get("User-Agent") != "swapos/9.9.9" {
			t.Errorf("User-Agent = %q", r.Header.Get("User-Agent"))
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

var endpointHeaders = []string{"Authorization", "anthropic-beta", "User-Agent", "Accept"}

func endpointSrc(url string, h http.HandlerFunc, t *testing.T) *EndpointSource {
	srv := strictServer(t, "GET", "/api/oauth/usage", endpointHeaders, h)
	_ = url
	return &EndpointSource{BaseURL: srv.URL, Token: tokenFn, UserAgent: "swapos/9.9.9", Now: fixedNow}
}

func body(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(s))
	}
}

func TestEndpointFullPayload(t *testing.T) {
	s := endpointSrc("", body(`{
	  "five_hour": {"utilization": 41.5, "resets_at": "2026-11-24T15:00:00.123456+00:00"},
	  "seven_day": {"utilization": 12, "resets_at": "2026-11-30T00:00:00Z"},
	  "seven_day_opus": {"utilization": 77, "resets_at": "2026-11-30T00:00:00Z"},
	  "seven_day_oauth_apps": null,
	  "limits": [
	    {"kind":"weekly_scoped","scope":{"model":{"display_name":"Sonnet"}},"percent":33,"resets_at":"2026-11-29T00:00:00Z"},
	    {"kind":"weekly_scoped","scope":{"model":{"display_name":"Opus"}},"percent":1,"resets_at":"2026-11-29T00:00:00Z"},
	    {"kind":"weekly_scoped","scope":{"model":{"display_name":"Mystery"}},"percent":5},
	    {"kind":"other","percent":9}
	  ],
	  "extra_usage": {"is_enabled": true},
	  "unknown_key": [1,2,3]
	}`), t)
	u, err := s.Read(context.Background(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if u.Source != "endpoint" || !u.FetchedAt.Equal(t0) {
		t.Fatalf("meta: %+v", u)
	}
	want := map[string]float64{"5h": 41.5, "weekly": 12, "weekly:opus": 77, "weekly:sonnet": 33}
	if len(u.Windows) != len(want) {
		t.Fatalf("windows: %+v", u.Windows)
	}
	for k, v := range want {
		if u.Windows[k].UsedPct != v {
			t.Errorf("%s = %v want %v", k, u.Windows[k].UsedPct, v)
		}
	}
	if !u.Windows["5h"].ResetsAt.Equal(time.Date(2026, 11, 24, 15, 0, 0, 123456000, time.UTC)) {
		t.Errorf("5h resets_at = %v", u.Windows["5h"].ResetsAt)
	}
}

func TestEndpointPartialAndClamp(t *testing.T) {
	s := endpointSrc("", body(`{"five_hour":{"utilization":140,"resets_at":null},"seven_day":null}`), t)
	u, err := s.Read(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if len(u.Windows) != 1 || u.Windows["5h"].UsedPct != 100 || !u.Windows["5h"].ResetsAt.IsZero() {
		t.Fatalf("%+v", u.Windows)
	}
}

func TestEndpointBadPayloads(t *testing.T) {
	for name, b := range map[string]string{
		"garbage":      `<html>`,
		"empty object": `{}`,
		"null":         `null`,
		"array":        `[]`,
		"negative":     `{"five_hour":{"utilization":-1}}`,
		"nan string":   `{"five_hour":{"utilization":"NaN"}}`,
		"huge":         `{"five_hour":{"utilization":1e999}}`,
		"bad time":     `{"five_hour":{"utilization":1,"resets_at":"tomorrow"}}`,
		"bad window":   `{"five_hour":[1]}`,
		"bad limits":   `{"five_hour":{"utilization":1},"limits":{"x":1}}`,
		"neg in limit": `{"limits":[{"kind":"weekly_scoped","scope":{"model":{"display_name":"Opus"}},"percent":-3}]}`,
		"neg model":    `{"five_hour":{"utilization":1},"seven_day_opus":{"utilization":-1}}`,
		"neg weekly":   `{"seven_day":{"utilization":-1}}`,
		"bad weekly":   `{"seven_day":"x"}`,
	} {
		s := endpointSrc("", body(b), t)
		_, err := s.Read(context.Background(), "a")
		if !errors.Is(err, ErrBadResponse) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestEndpointOversizedBody(t *testing.T) {
	s := endpointSrc("", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":1},"pad":"` + strings.Repeat("x", maxBody+10) + `"}`))
	}, t)
	if _, err := s.Read(context.Background(), "a"); !errors.Is(err, ErrBadResponse) {
		t.Fatalf("err = %v", err)
	}
}

func status(code int, hdr map[string]string, bodyText string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range hdr {
			w.Header().Set(k, v)
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(bodyText))
	}
}

func TestEndpointErrors(t *testing.T) {
	leaky := `{"error":"` + testToken + `"}`
	cases := []struct {
		name  string
		h     http.HandlerFunc
		check func(error) bool
		class string
	}{
		{"401", status(401, nil, leaky), func(e error) bool { return errors.Is(e, ErrUnauthorized) }, "unauthorized"},
		{"403", status(403, nil, leaky), func(e error) bool { return errors.Is(e, ErrUnauthorized) }, "unauthorized"},
		{"500", status(500, nil, leaky), func(e error) bool { return errors.Is(e, ErrServer) }, "server"},
		{"404", status(404, nil, leaky), func(e error) bool { return errors.Is(e, ErrServer) }, "server"},
		{"429 N", status(429, map[string]string{"Retry-After": "120"}, leaky), func(e error) bool {
			var rl *RateLimitedError
			return errors.As(e, &rl) && rl.RetryAfter == 120*time.Second && !rl.Saturated
		}, "rate_limited"},
		{"429 zero", status(429, map[string]string{"Retry-After": "0"}, leaky), func(e error) bool {
			var rl *RateLimitedError
			return errors.As(e, &rl) && rl.RetryAfter == 0 && rl.Saturated
		}, "saturated"},
		{"429 missing", status(429, nil, leaky), func(e error) bool {
			var rl *RateLimitedError
			return errors.As(e, &rl) && rl.Saturated
		}, "saturated"},
		{"429 junk", status(429, map[string]string{"Retry-After": "soon"}, leaky), func(e error) bool {
			var rl *RateLimitedError
			return errors.As(e, &rl) && rl.Saturated
		}, "saturated"},
		{"429 date", status(429, map[string]string{"Retry-After": t0.Add(90 * time.Second).Format(http.TimeFormat)}, leaky), func(e error) bool {
			var rl *RateLimitedError
			return errors.As(e, &rl) && rl.RetryAfter == 90*time.Second
		}, "rate_limited"},
		{"429 huge", status(429, map[string]string{"Retry-After": "99999999"}, leaky), func(e error) bool {
			var rl *RateLimitedError
			return errors.As(e, &rl) && rl.RetryAfter == maxRetryAfter
		}, "rate_limited"},
		{"redirect", status(302, map[string]string{"Location": "http://127.0.0.1:1/x"}, ""), func(e error) bool { return errors.Is(e, ErrServer) }, "server"},
	}
	for _, c := range cases {
		s := endpointSrc("", c.h, t)
		_, err := s.Read(context.Background(), "a")
		if err == nil || !c.check(err) {
			t.Errorf("%s: err = %v", c.name, err)
			continue
		}
		if ErrorClass(err) != c.class {
			t.Errorf("%s: class = %q want %q", c.name, ErrorClass(err), c.class)
		}
		if strings.Contains(err.Error(), "TESTSECRET") || strings.Contains(err.Error(), "sk-ant") {
			t.Errorf("%s: error leaks: %v", c.name, err)
		}
	}
}

func TestEndpointSlow(t *testing.T) {
	release := make(chan struct{})
	s := endpointSrc("", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}, t)
	t.Cleanup(func() { close(release) })
	s.Timeout = 50 * time.Millisecond
	_, err := s.Read(context.Background(), "a")
	if !errors.Is(err, ErrTransport) || !errors.Is(err, context.DeadlineExceeded) || ErrorClass(err) != "timeout" {
		t.Fatalf("err = %v class %q", err, ErrorClass(err))
	}
}

func TestEndpointTransportAndTokenErrors(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // connection refused
	s := &EndpointSource{BaseURL: url, Token: tokenFn}
	_, err := s.Read(context.Background(), "a")
	if !errors.Is(err, ErrTransport) || ErrorClass(err) != "transport" || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("err = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Read(ctx, "a"); ErrorClass(err) != "canceled" {
		t.Fatalf("canceled: %v", err)
	}

	boom := errors.New("boom")
	for _, tf := range []struct {
		fn   func(string) (string, error)
		want error
	}{
		{nil, ErrNoToken},
		{func(string) (string, error) { return "", nil }, ErrNoToken},
		{func(string) (string, error) { return "", boom }, boom},
		{func(string) (string, error) { return "", ErrTokenExpired }, ErrTokenExpired},
	} {
		s := &EndpointSource{BaseURL: "http://127.0.0.1:1", Token: tf.fn}
		_, err := s.Read(context.Background(), "a")
		if !errors.Is(err, tf.want) {
			t.Errorf("token err = %v want %v", err, tf.want)
		}
		h := &HeaderSource{BaseURL: "http://127.0.0.1:1", Token: tf.fn}
		if _, err := h.Read(context.Background(), "a"); !errors.Is(err, tf.want) {
			t.Errorf("header token err = %v want %v", err, tf.want)
		}
	}
}

func TestEndpointDefaults(t *testing.T) {
	s := &EndpointSource{Token: tokenFn}
	if s.Name() != "endpoint" || userAgentOr("") == "" || nowFn(nil)().IsZero() {
		t.Fatal("defaults")
	}
	var h HeaderSource
	if h.Name() != "header" {
		t.Fatal("header name")
	}
	for _, e := range []error{nil, errors.New("x"), fmt.Errorf("w: %w", ErrNoUsageScope), ErrBadResponse, ErrNoToken, ErrTokenExpired} {
		_ = ErrorClass(e)
	}
	if ErrorClass(errors.New("x")) != "error" || ErrorClass(nil) != "" || ErrorClass(ErrNoUsageScope) != "no_usage_scope" ||
		ErrorClass(ErrNoToken) != "no_token" || ErrorClass(ErrTokenExpired) != "token_expired" || ErrorClass(ErrBadResponse) != "bad_response" {
		t.Fatal("classes")
	}
	if (&RateLimitedError{Saturated: true}).Error() == "" || (&RateLimitedError{RetryAfter: time.Second}).Error() == "" {
		t.Fatal("rate limited text")
	}
}

// ---- header probe ----

var headerHeaders = []string{"Authorization", "anthropic-beta", "User-Agent", "anthropic-version", "Content-Type"}

func headerSrc(t *testing.T, h http.HandlerFunc) *HeaderSource {
	srv := strictServer(t, "POST", "/v1/messages", headerHeaders, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("anthropic-version") != "2023-06-01" {
			t.Errorf("anthropic-version = %q", r.Header.Get("anthropic-version"))
		}
		h(w, r)
	})
	return &HeaderSource{BaseURL: srv.URL, Token: tokenFn, UserAgent: "swapos/9.9.9", Now: fixedNow}
}

func unified(code int, extra map[string]string) http.HandlerFunc {
	h := map[string]string{
		"anthropic-ratelimit-unified-5h-utilization": "0.42",
		"anthropic-ratelimit-unified-5h-reset":       "1795600000",
		"anthropic-ratelimit-unified-7d-utilization": "0.1",
		"anthropic-ratelimit-unified-7d-reset":       "1796000000",
		"anthropic-ratelimit-unified-status":         "allowed",
	}
	for k, v := range extra {
		h[k] = v
	}
	return status(code, h, `{"type":"message"}`)
}

func TestHeaderProbeRequestAndReading(t *testing.T) {
	var gotBody string
	s := headerSrc(t, func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 2048)
		n, _ := r.Body.Read(b)
		gotBody = string(b[:n])
		unified(200, nil)(w, r)
	})
	u, err := s.Read(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"model":"claude-haiku-5-5"`, `"max_tokens":1`, `You are Claude Code, Anthropic's official CLI for Claude.`} {
		if !strings.Contains(gotBody, want) && !strings.Contains(gotBody, strings.ReplaceAll(want, "'", `'`)) {
			t.Errorf("body lacks %s: %s", want, gotBody)
		}
	}
	w5, w7 := u.Windows["5h"], u.Windows["weekly"]
	if u.Source != "header" || w5.UsedPct != 42 || w5.ResetsAt.Unix() != 1795600000 || w7.UsedPct != 10 || w7.ResetsAt.Unix() != 1796000000 {
		t.Fatalf("%+v", u)
	}
	s.Model = "claude-sonnet-5-5"
	s.HTTP = http.DefaultClient
	if _, err := s.Read(context.Background(), "a"); err != nil || !strings.Contains(gotBody, "claude-sonnet-5-5") {
		t.Fatalf("custom model: %v %s", err, gotBody)
	}
}

func TestHeaderProbe429IsStillAReading(t *testing.T) {
	s := headerSrc(t, unified(429, map[string]string{
		"anthropic-ratelimit-unified-status":               "rejected",
		"anthropic-ratelimit-unified-representative-claim": "five_hour",
		"Retry-After": "60",
	}))
	u, err := s.Read(context.Background(), "a")
	var rl *RateLimitedError
	if !errors.As(err, &rl) || rl.RetryAfter != time.Minute || rl.Saturated {
		t.Fatalf("429 with headers must also report the rate limit: %v", err)
	}
	if u.Windows["5h"].UsedPct != 100 || u.Windows["weekly"].UsedPct != 10 {
		t.Fatalf("%+v", u.Windows)
	}
	// rejected without a claim fills every window
	s = headerSrc(t, unified(200, map[string]string{"anthropic-ratelimit-unified-status": "rejected"}))
	u, err = s.Read(context.Background(), "a")
	if err != nil || u.Windows["5h"].UsedPct != 100 || u.Windows["weekly"].UsedPct != 100 {
		t.Fatalf("%+v %v", u.Windows, err)
	}
}

func TestHeaderProbeErrors(t *testing.T) {
	for name, c := range map[string]struct {
		h    http.HandlerFunc
		want func(error) bool
	}{
		"401":            {status(401, nil, testToken), func(e error) bool { return errors.Is(e, ErrUnauthorized) }},
		"403":            {status(403, nil, ""), func(e error) bool { return errors.Is(e, ErrUnauthorized) }},
		"500":            {status(500, nil, ""), func(e error) bool { return errors.Is(e, ErrServer) }},
		"200 no headers": {status(200, nil, "{}"), func(e error) bool { return errors.Is(e, ErrBadResponse) }},
		"429 no headers": {status(429, map[string]string{"Retry-After": "7"}, ""), func(e error) bool {
			var rl *RateLimitedError
			return errors.As(e, &rl) && rl.RetryAfter == 7*time.Second
		}},
		"nan utilization":  {unified(200, map[string]string{"anthropic-ratelimit-unified-5h-utilization": "NaN"}), func(e error) bool { return errors.Is(e, ErrBadResponse) }},
		"neg utilization":  {unified(200, map[string]string{"anthropic-ratelimit-unified-7d-utilization": "-0.1"}), func(e error) bool { return errors.Is(e, ErrBadResponse) }},
		"junk utilization": {unified(200, map[string]string{"anthropic-ratelimit-unified-7d-utilization": "x"}), func(e error) bool { return errors.Is(e, ErrBadResponse) }},
		"junk reset":       {unified(200, map[string]string{"anthropic-ratelimit-unified-5h-reset": "soon"}), func(e error) bool { return errors.Is(e, ErrBadResponse) }},
		"neg reset":        {unified(200, map[string]string{"anthropic-ratelimit-unified-5h-reset": "-5"}), func(e error) bool { return errors.Is(e, ErrBadResponse) }},
	} {
		_, err := headerSrc(t, c.h).Read(context.Background(), "a")
		if err == nil || !c.want(err) {
			t.Errorf("%s: err = %v", name, err)
		} else if strings.Contains(err.Error(), "TESTSECRET") {
			t.Errorf("%s: leaks token", name)
		}
	}
	// missing reset header is fine: ResetsAt stays zero, over-100 utilization is clamped
	s := headerSrc(t, status(200, map[string]string{"anthropic-ratelimit-unified-5h-utilization": "1.7"}, ""))
	u, err := s.Read(context.Background(), "a")
	if err != nil || u.Windows["5h"].UsedPct != 100 || !u.Windows["5h"].ResetsAt.IsZero() {
		t.Fatalf("%+v %v", u, err)
	}
	// transport error and timeout
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if _, err := (&HeaderSource{BaseURL: url, Token: tokenFn}).Read(context.Background(), "a"); !errors.Is(err, ErrTransport) {
		t.Fatalf("transport: %v", err)
	}
}

func TestParseUnifiedHeadersEmpty(t *testing.T) {
	w, ok := parseUnifiedHeaders(http.Header{}, t0)
	if ok || w != nil {
		t.Fatal("empty headers must not be a reading")
	}
}
