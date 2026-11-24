package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
)

// EndpointSource reads the OAuth usage endpoint (ADR-0012 source 1).
type EndpointSource struct {
	BaseURL   string                               // default https://api.anthropic.com
	HTTP      *http.Client                         // default: no redirects, no own timeout
	Token     func(account string) (string, error) // OAuth access token of the account
	UserAgent string                               // e.g. "swapos/1.2.3"
	Timeout   time.Duration                        // per request, default 5 s
	Now       func() time.Time                     // default time.Now; stamps FetchedAt
}

// Name implements Source.
func (s *EndpointSource) Name() string { return "endpoint" }

// Read implements Source. It makes one GET request; the token goes only into
// the Authorization header.
func (s *EndpointSource) Read(ctx context.Context, acct string) (account.Usage, error) {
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/oauth/usage", nil)
	if err != nil {
		return account.Usage{}, fmt.Errorf("%w: bad request", ErrTransport)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("anthropic-beta", betaHeader)
	req.Header.Set("User-Agent", userAgentOr(s.UserAgent))
	req.Header.Set("Accept", "application/json")
	now := nowFn(s.Now)
	resp, err := httpDo(s.HTTP, req)
	if err != nil {
		return account.Usage{}, transportErr(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
		return account.Usage{}, classifyStatus(resp, now())
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return account.Usage{}, transportErr(ctx, err)
	}
	if len(body) > maxBody {
		return account.Usage{}, ErrBadResponse
	}
	at := now()
	w, err := parseEndpoint(body, at)
	if err != nil {
		return account.Usage{}, err
	}
	return account.Usage{Windows: w, FetchedAt: at, Source: s.Name()}, nil
}

func nowFn(f func() time.Time) func() time.Time {
	if f == nil {
		return time.Now
	}
	return f
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// defaultClient never follows redirects, so the Authorization header cannot
// be replayed anywhere else. Its transport is http.DefaultTransport, so the
// proxy settings of the environment (HTTPS_PROXY, ...) apply, as operators
// behind a proxy need.
var defaultClient = &http.Client{CheckRedirect: noRedirect}

// httpDo sends req. An injected client is copied with CheckRedirect forced to
// "never follow", so a redirect is never followed with the token.
func httpDo(c *http.Client, req *http.Request) (*http.Response, error) {
	if c == nil {
		c = defaultClient
	} else {
		cc := *c
		cc.CheckRedirect = noRedirect
		c = &cc
	}
	return c.Do(req)
}

// transportErr drops the underlying error text (it can contain URLs).
func transportErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%w: %w", ErrTransport, ctx.Err())
	}
	return ErrTransport
}

// rawWindow is one usage window as the endpoint reports it. Fields are
// pointers so null and absent are both "not reported".
type rawWindow struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    *string  `json:"resets_at"`
}

// rawLimit is an entry of the "limits" array.
type rawLimit struct {
	Kind     string   `json:"kind"`
	Percent  *float64 `json:"percent"`
	ResetsAt *string  `json:"resets_at"`
	Scope    struct {
		Model struct {
			DisplayName string `json:"display_name"`
		} `json:"model"`
	} `json:"scope"`
}

// parseEndpoint decodes the usage document. Unknown keys are ignored; a
// negative or non-finite value rejects the whole reading.
func parseEndpoint(body []byte, now time.Time) (map[string]account.WindowUsage, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil || top == nil {
		return nil, ErrBadResponse
	}
	out := map[string]account.WindowUsage{}
	put := func(name string, pct *float64, resets *string) error {
		if pct == nil {
			return nil
		}
		if !validPct(*pct) {
			return ErrBadResponse
		}
		w := account.WindowUsage{UsedPct: clampPct(*pct)}
		if resets != nil && *resets != "" {
			t, err := time.Parse(time.RFC3339, *resets)
			if err != nil {
				return ErrBadResponse
			}
			w.ResetsAt = clampReset(t.UTC(), now)
		}
		out[name] = w
		return nil
	}
	window := func(key, name string) error {
		raw, ok := top[key]
		if !ok || string(raw) == "null" {
			return nil
		}
		var rw rawWindow
		if json.Unmarshal(raw, &rw) != nil {
			return ErrBadResponse
		}
		return put(name, rw.Utilization, rw.ResetsAt)
	}
	if err := window("five_hour", account.Window5h); err != nil {
		return nil, err
	}
	if err := window("seven_day", account.WindowWeekly); err != nil {
		return nil, err
	}
	for key := range top {
		fam, ok := strings.CutPrefix(key, "seven_day_")
		if !ok {
			continue
		}
		if name := account.ModelWindow(fam); name != "" {
			if err := window(key, name); err != nil {
				return nil, err
			}
		}
	}
	if raw, ok := top["limits"]; ok && string(raw) != "null" {
		var ls []rawLimit
		if json.Unmarshal(raw, &ls) != nil {
			return nil, ErrBadResponse
		}
		for _, l := range ls {
			if l.Kind != "weekly_scoped" {
				continue
			}
			name := account.ModelWindow(l.Scope.Model.DisplayName)
			if name == "" {
				continue
			}
			if _, dup := out[name]; dup {
				continue // the seven_day_<model> object wins
			}
			if err := put(name, l.Percent, l.ResetsAt); err != nil {
				return nil, err
			}
		}
	}
	if len(out) == 0 {
		return nil, ErrBadResponse
	}
	return out, nil
}
