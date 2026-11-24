package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
)

const (
	defaultProbeModel = "claude-haiku-5-5"
	probeSystem       = "You are Claude Code, Anthropic's official CLI for Claude."
)

// HeaderSource is the opt-in header probe (ADR-0012 source 3): one 1-token
// request whose rate-limit headers carry the usage. It spends quota, so only
// wire it when usage.header_probe is true.
type HeaderSource struct {
	BaseURL   string
	HTTP      *http.Client
	Token     func(account string) (string, error)
	UserAgent string
	Model     string // default claude-haiku-5-5
	Timeout   time.Duration
	Now       func() time.Time
}

// Name implements Source.
func (s *HeaderSource) Name() string { return "header" }

// Read implements Source.
func (s *HeaderSource) Read(ctx context.Context, acct string) (account.Usage, error) {
	if s.Token == nil {
		return account.Usage{}, ErrNoToken
	}
	tok, err := s.Token(acct)
	if err != nil {
		return account.Usage{}, err
	}
	if tok == "" {
		return account.Usage{}, ErrNoToken
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	base, err := baseURL(s.BaseURL)
	if err != nil {
		return account.Usage{}, err
	}
	model := s.Model
	if model == "" {
		model = defaultProbeModel
	}
	body, err := json.Marshal(map[string]any{
		"model":      model,
		"max_tokens": 1,
		"system":     probeSystem,
		"messages":   []map[string]string{{"role": "user", "content": "hi"}},
	})
	if err != nil {
		return account.Usage{}, ErrTransport
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return account.Usage{}, fmt.Errorf("%w: bad request", ErrTransport)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("anthropic-beta", betaHeader)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgentOr(s.UserAgent))
	now := nowFn(s.Now)
	resp, err := httpDo(s.HTTP, req)
	if err != nil {
		return account.Usage{}, transportErr(ctx, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return account.Usage{}, ErrUnauthorized
	}
	at := now()
	w, ok := parseUnifiedHeaders(resp.Header, at)
	if ok && resp.StatusCode == http.StatusOK {
		return account.Usage{Windows: w, FetchedAt: at, Source: s.Name()}, nil
	}
	if ok && resp.StatusCode == http.StatusTooManyRequests {
		// A 429 that carries the unified headers is still a valid reading, and
		// also a rate limit: both are returned, so the poller stores the reading
		// and applies the Retry-After block to this source.
		return account.Usage{Windows: w, FetchedAt: at, Source: s.Name()}, rateLimited(resp.Header.Get("Retry-After"), at)
	}
	if resp.StatusCode == http.StatusOK {
		return account.Usage{}, ErrBadResponse
	}
	return account.Usage{}, classifyStatus(resp, now())
}

// parseUnifiedHeaders reads anthropic-ratelimit-unified-{5h,7d}-{utilization,
// reset} and -status. ok is false when no window could be read.
func parseUnifiedHeaders(h http.Header, now time.Time) (map[string]account.WindowUsage, bool) {
	out := map[string]account.WindowUsage{}
	for _, p := range []struct{ hdr, win string }{{"5h", account.Window5h}, {"7d", account.WindowWeekly}} {
		pre := "anthropic-ratelimit-unified-" + p.hdr
		u := h.Get(pre + "-utilization")
		if u == "" {
			continue
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(u), 64)
		if err != nil || !validPct(f) {
			return nil, false
		}
		w := account.WindowUsage{UsedPct: clampPct(f * 100)}
		if r := strings.TrimSpace(h.Get(pre + "-reset")); r != "" {
			n, err := strconv.ParseFloat(r, 64)
			if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n > 1<<40 {
				return nil, false
			}
			if n > 0 {
				w.ResetsAt = clampReset(time.Unix(int64(n), 0).UTC(), now)
			}
		}
		out[p.win] = w
	}
	if len(out) == 0 {
		return nil, false
	}
	if strings.EqualFold(strings.TrimSpace(h.Get("anthropic-ratelimit-unified-status")), "rejected") {
		// Rejected: the window named by the representative claim is full; when the
		// claim is missing or unknown, every window we know is.
		claim := h.Get("anthropic-ratelimit-unified-representative-claim")
		target := map[string]string{"five_hour": account.Window5h, "seven_day": account.WindowWeekly}[claim]
		for name, w := range out {
			if target == "" || name == target {
				w.UsedPct = 100
				out[name] = w
			}
		}
	}
	return out, true
}
