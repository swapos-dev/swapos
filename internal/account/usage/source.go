// Package usage keeps a current account.Usage per account (ADR-0012).
//
// Three sources feed it: the OAuth usage endpoint (EndpointSource), limit
// events from job transcripts (ApplyLimit, Poller.Limit) and the opt-in header
// probe (HeaderSource). The Poller owns cadence, backoff and staleness; the
// policy engine in package account only sees the resulting account.Usage.
//
// Secrets: OAuth tokens and server response bodies never appear in an error,
// a Status or a log line of this package.
package usage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
)

// Source reads the current usage of one account. Read normally returns either
// a reading or an error. The one exception: a *RateLimitedError together with a
// non-empty reading means "valid reading, and also back off" (HeaderSource on a
// 429 that carries rate-limit headers).
type Source interface {
	Name() string
	Read(ctx context.Context, account string) (account.Usage, error)
}

// Errors returned by sources. They carry no server text and no token.
var (
	// ErrUnauthorized: HTTP 401/403, the token expired or has the wrong scope.
	ErrUnauthorized = errors.New("usage: unauthorized (token expired or wrong scope)")
	// ErrNoToken: the account has no OAuth access token.
	ErrNoToken = errors.New("usage: no access token")
	// ErrTokenExpired: the access token's expiresAt has passed; no request was made.
	ErrTokenExpired = errors.New("usage: access token expired")
	// ErrNoUsageScope: a setup token (user:inference only) cannot read usage;
	// no request was made.
	ErrNoUsageScope = errors.New("usage: token lacks the usage scope (setup token)")
	// ErrBadResponse: the answer was not a usage reading we understand.
	ErrBadResponse = errors.New("usage: unusable response")
	// ErrServer: a non-success HTTP status other than 401/403/429.
	ErrServer = errors.New("usage: server error")
	// ErrTransport: the request failed before an HTTP answer (network, timeout).
	ErrTransport = errors.New("usage: transport error")
)

// RateLimitedError is an HTTP 429. Saturated means Retry-After was 0 or
// missing, i.e. the server gives no usable wait.
type RateLimitedError struct {
	RetryAfter time.Duration
	Saturated  bool
}

func (e *RateLimitedError) Error() string {
	if e.Saturated {
		return "usage: rate limited (saturated)"
	}
	return fmt.Sprintf("usage: rate limited (retry after %s)", e.RetryAfter)
}

// maxRetryAfter bounds what a server can make us wait on its word alone.
const maxRetryAfter = 24 * time.Hour

// ErrorClass names an error for Status without any server text.
func ErrorClass(err error) string {
	var rl *RateLimitedError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &rl):
		if rl.Saturated {
			return "saturated"
		}
		return "rate_limited"
	case errors.Is(err, ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, ErrNoToken):
		return "no_token"
	case errors.Is(err, ErrTokenExpired):
		return "token_expired"
	case errors.Is(err, ErrNoUsageScope):
		return "no_usage_scope"
	case errors.Is(err, ErrBadResponse):
		return "bad_response"
	case errors.Is(err, ErrServer):
		return "server"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, ErrTransport):
		return "transport"
	}
	return "error"
}

const (
	defaultBaseURL = "https://api.anthropic.com"
	betaHeader     = "oauth-2025-04-20"
	defaultTimeout = 5 * time.Second
	maxBody        = 1 << 20
)

// maxResetHorizon bounds every reset time we accept from a server or a
// transcript: now plus 8 days (the longest window is 7 days).
const maxResetHorizon = 8 * 24 * time.Hour

func clampReset(t, now time.Time) time.Time {
	if lim := now.Add(maxResetHorizon); t.After(lim) {
		return lim
	}
	return t
}

// ErrBadBaseURL: the base URL is not https (loopback hosts excepted).
var ErrBadBaseURL = errors.New("usage: base URL must be https")

// baseURL validates and normalises a base URL. The token goes to this host, so
// it must be https; plain http is accepted for loopback hosts only (tests).
func baseURL(s string) (string, error) {
	s = strings.TrimRight(s, "/")
	if s == "" {
		return defaultBaseURL, nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil {
		return "", ErrBadBaseURL
	}
	switch u.Scheme {
	case "https":
		return s, nil
	case "http":
		if ip := net.ParseIP(u.Hostname()); (ip != nil && ip.IsLoopback()) || u.Hostname() == "localhost" {
			return s, nil
		}
	}
	return "", ErrBadBaseURL
}

// classifyStatus turns a non-success HTTP status into a typed error. now is
// used to read an HTTP-date Retry-After.
func classifyStatus(resp *http.Response, now time.Time) error {
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrUnauthorized
	case http.StatusTooManyRequests:
		return rateLimited(resp.Header.Get("Retry-After"), now)
	}
	return fmt.Errorf("%w: status %d", ErrServer, resp.StatusCode)
}

func rateLimited(h string, now time.Time) *RateLimitedError {
	h = strings.TrimSpace(h)
	var d time.Duration
	if n, err := strconv.ParseInt(h, 10, 64); err == nil {
		if n > 0 {
			d = time.Duration(min(n, int64(maxRetryAfter/time.Second))) * time.Second
		}
	} else if t, err := http.ParseTime(h); err == nil && t.After(now) {
		d = min(t.Sub(now), maxRetryAfter)
	}
	return &RateLimitedError{RetryAfter: d, Saturated: d <= 0}
}

// validPct reports whether v is a usable percentage input (finite, >= 0).
func validPct(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 }

func clampPct(v float64) float64 { return math.Min(v, 100) }

// userAgentOr returns ua, or a generic swapos agent string.
func userAgentOr(ua string) string {
	if ua == "" {
		return "swapos/0.0.0-dev"
	}
	return ua
}
