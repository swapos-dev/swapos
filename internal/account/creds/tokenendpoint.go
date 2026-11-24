package creds

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"
)

// The OAuth token endpoint of Claude Code's public client (ADR-0013). It is not
// part of the public API documentation and can change; this file is the only
// place that knows it.
const (
	// DefaultTokenURL is where HTTPTokenEndpoint posts the refresh request.
	DefaultTokenURL = "https://platform.claude.com/v1/oauth/token"
	// ClientID is Claude Code's public OAuth client id.
	ClientID = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"

	tokenTimeout = 30 * time.Second
	maxTokenBody = 64 << 10
)

// Errors of a token refresh. None of them carries a token or a response body.
var (
	// ErrDeadGrant: the endpoint says the refresh token is no longer valid
	// (invalid_grant / invalid_client). The login needs a new sign-in.
	ErrDeadGrant = errors.New("creds: refresh token rejected (invalid_grant)")
	// ErrLostResponse: the request was written but no usable response arrived.
	// The endpoint may have rotated the token; the same token may be sent once
	// more within 30 s (ADR-0013), never later.
	ErrLostResponse = errors.New("creds: token response lost")
	// ErrTokenTransport: the request could not be sent (DNS, connect, TLS).
	ErrTokenTransport = errors.New("creds: token endpoint unreachable")
	// ErrTokenStatus: the endpoint refused with a 4xx OAuth error (for example
	// invalid_request): the refresh token was not used up.
	ErrTokenStatus = errors.New("creds: token endpoint answered with an error status")
)

// TokenResponse is the endpoint's answer to a refresh. It holds secrets: its
// String form hides them.
type TokenResponse struct {
	AccessToken  string
	RefreshToken string // empty: the endpoint did not rotate it
	ExpiresIn    time.Duration
	Scope        string // space separated; empty: not reported
}

// String implements fmt.Stringer so a stray %v does not print the tokens.
func (TokenResponse) String() string { return "creds.TokenResponse{redacted}" }

// GoString implements fmt.GoStringer for %#v.
func (TokenResponse) GoString() string { return "creds.TokenResponse{redacted}" }

// TokenEndpoint exchanges a refresh token for new tokens.
type TokenEndpoint interface {
	// Refresh returns ErrDeadGrant, ErrLostResponse or another error from
	// this package; the error text never contains a token or a response body.
	Refresh(ctx context.Context, refreshToken string) (TokenResponse, error)
}

// RefreshErrorClass names the class of an error from TokenEndpoint.Refresh for
// logs and the audit log.
func RefreshErrorClass(err error) string {
	switch {
	case errors.Is(err, ErrDeadGrant):
		return "invalid_grant"
	case errors.Is(err, ErrLostResponse):
		return "lost_response"
	case errors.Is(err, ErrTokenTransport):
		return "transport"
	case errors.Is(err, ErrTokenStatus):
		return "status"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	}
	return "other"
}

// HTTPTokenEndpoint is the HTTP implementation of TokenEndpoint.
type HTTPTokenEndpoint struct {
	URL       string        // default DefaultTokenURL
	HTTP      *http.Client  // default: no redirects; redirects are never followed
	Timeout   time.Duration // per request, default 30 s
	UserAgent string
}

var _ TokenEndpoint = (*HTTPTokenEndpoint)(nil)

var tokenClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type refreshRequest struct {
	GrantType    string `json:"grant_type"`
	RefreshToken string `json:"refresh_token"`
	ClientID     string `json:"client_id"`
}

// Refresh implements TokenEndpoint.
func (e *HTTPTokenEndpoint) Refresh(ctx context.Context, refreshToken string) (TokenResponse, error) {
	if refreshToken == "" {
		return TokenResponse{}, fmt.Errorf("%w: no refresh token", ErrBadFile)
	}
	timeout := e.Timeout
	if timeout <= 0 {
		timeout = tokenTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	url := e.URL
	if url == "" {
		url = DefaultTokenURL
	}
	body, err := json.Marshal(refreshRequest{GrantType: "refresh_token", RefreshToken: refreshToken, ClientID: ClientID})
	if err != nil {
		return TokenResponse{}, ErrTokenTransport
	}
	var wrote atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(i httptrace.WroteRequestInfo) {
			if i.Err == nil {
				wrote.Store(true)
			}
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return TokenResponse{}, ErrTokenTransport
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if e.UserAgent != "" {
		req.Header.Set("User-Agent", e.UserAgent)
	}
	c := e.HTTP
	if c == nil {
		c = tokenClient
	} else {
		cc := *c
		cc.CheckRedirect = tokenClient.CheckRedirect
		c = &cc
	}
	lost := func() error {
		if wrote.Load() {
			return ErrLostResponse
		}
		return ErrTokenTransport
	}
	resp, err := c.Do(req)
	if err != nil {
		return TokenResponse{}, lost() // the transport's text can quote the URL
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBody+1))
	if err != nil {
		return TokenResponse{}, lost()
	}
	// From here on the request was written. Only a 4xx that carries an OAuth
	// error object proves the server did not rotate the token; every other
	// answer (a 200 we cannot use, other 2xx, 3xx, 5xx, 408, 425, 429, a 4xx
	// without a parseable OAuth error) may have rotated it and the answer got
	// lost on the way, so it gets the same recovery as a lost response: one
	// immediate retry with the same token, then relogin_required.
	if resp.StatusCode == http.StatusOK {
		if len(data) > maxTokenBody {
			return TokenResponse{}, ErrLostResponse
		}
		tr, ok := parseTokenResponse(data)
		if !ok {
			return TokenResponse{}, ErrLostResponse
		}
		return tr, nil
	}
	if resp.StatusCode < 400 || resp.StatusCode > 499 || len(data) > maxTokenBody {
		return TokenResponse{}, ErrLostResponse
	}
	switch resp.StatusCode {
	case http.StatusRequestTimeout, 425, http.StatusTooManyRequests:
		return TokenResponse{}, ErrLostResponse
	}
	var er struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(data, &er) != nil || er.Error == "" {
		return TokenResponse{}, ErrLostResponse
	}
	if (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized) &&
		(er.Error == "invalid_grant" || er.Error == "invalid_client") {
		return TokenResponse{}, ErrDeadGrant
	}
	return TokenResponse{}, fmt.Errorf("%w: HTTP %d", ErrTokenStatus, resp.StatusCode)
}

func parseTokenResponse(data []byte) (TokenResponse, bool) {
	var v struct {
		Access  string      `json:"access_token"`
		Refresh string      `json:"refresh_token"`
		Expires json.Number `json:"expires_in"`
		Scope   string      `json:"scope"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&v) != nil || v.Access == "" {
		return TokenResponse{}, false
	}
	secs, err := v.Expires.Float64()
	if err != nil || !(secs > 0) || secs > math.MaxInt32 {
		return TokenResponse{}, false
	}
	return TokenResponse{
		AccessToken:  v.Access,
		RefreshToken: v.Refresh,
		ExpiresIn:    time.Duration(secs * float64(time.Second)),
		Scope:        strings.TrimSpace(v.Scope),
	}, true
}
