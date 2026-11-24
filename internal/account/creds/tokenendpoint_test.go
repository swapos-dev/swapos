package creds

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const epToken = "rt-SECRET-FAKE-VALUE"

func serve(t *testing.T, h http.HandlerFunc) *HTTPTokenEndpoint {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &HTTPTokenEndpoint{URL: srv.URL + "/v1/oauth/token", UserAgent: "swapos/test"}
}

func noToken(t *testing.T, err error) {
	t.Helper()
	if err != nil && (strings.Contains(err.Error(), epToken) || strings.Contains(err.Error(), "BODY-SECRET")) {
		t.Errorf("error leaks a secret: %v", err)
	}
}

func TestHTTPEndpointRequestShapeAndResponse(t *testing.T) {
	var got struct {
		method, path, ctype, ua string
		body                    map[string]string
	}
	ep := serve(t, func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path, got.ctype, got.ua = r.Method, r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("User-Agent")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got.body)
		_, _ = io.WriteString(w, `{"access_token":"at-1","refresh_token":"rt-1","expires_in":28800,"scope":"user:inference user:profile","token_type":"Bearer"}`)
	})
	tr, err := ep.Refresh(ctx, epToken)
	if err != nil {
		t.Fatal(err)
	}
	if got.method != "POST" || got.path != "/v1/oauth/token" || got.ctype != "application/json" || got.ua != "swapos/test" {
		t.Errorf("request: %+v", got)
	}
	want := map[string]string{"grant_type": "refresh_token", "refresh_token": epToken, "client_id": "9d1c250a-e61b-44d9-88ed-5944d1962f5e"}
	if len(got.body) != 3 || got.body["grant_type"] != want["grant_type"] || got.body["refresh_token"] != want["refresh_token"] || got.body["client_id"] != want["client_id"] {
		t.Errorf("body = %v", got.body)
	}
	if tr.AccessToken != "at-1" || tr.RefreshToken != "rt-1" || tr.ExpiresIn != 8*time.Hour || tr.Scope != "user:inference user:profile" {
		t.Errorf("response = %+v", tr)
	}
}

func TestHTTPEndpointOptionalFields(t *testing.T) {
	ep := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"at-1","expires_in":60}`)
	})
	tr, err := ep.Refresh(ctx, epToken)
	if err != nil || tr.RefreshToken != "" || tr.Scope != "" || tr.ExpiresIn != time.Minute {
		t.Fatalf("%+v %v", tr, err)
	}
}

func TestHTTPEndpointDeadGrant(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
	}{
		{400, `{"error":"invalid_grant","error_description":"BODY-SECRET"}`},
		{401, `{"error":"invalid_grant"}`},
		{400, `{"error":"invalid_client"}`},
		{401, `{"error":"invalid_client","detail":"BODY-SECRET"}`},
	} {
		ep := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		})
		_, err := ep.Refresh(ctx, epToken)
		if !errors.Is(err, ErrDeadGrant) {
			t.Errorf("%d %s: err = %v", c.status, c.body, err)
		}
		noToken(t, err)
	}
}

// A 4xx with a parseable OAuth error proves the token was not used up.
func TestHTTPEndpointOAuthErrorsAreNotRotated(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
	}{
		{400, `{"error":"invalid_request","msg":"BODY-SECRET"}`},
		{400, `{"error":"unsupported_grant_type"}`},
		{403, `{"error":"invalid_grant"}`}, // only 400/401 mean a dead grant
		{404, `{"error":"not_found"}`},
		{401, `{"error":"invalid_token"}`},
	} {
		ep := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		})
		_, err := ep.Refresh(ctx, epToken)
		if !errors.Is(err, ErrTokenStatus) || errors.Is(err, ErrDeadGrant) || errors.Is(err, ErrLostResponse) {
			t.Errorf("%d %s: err = %v", c.status, c.body, err)
		}
		noToken(t, err)
	}
}

// Anything else after the request was written may have rotated the token.
func TestHTTPEndpointAmbiguousStatusesAreLostResponses(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
	}{
		{500, `BODY-SECRET`},
		{502, ``},
		{503, `{"error":"overloaded"}`},
		{504, ``},
		{408, `{"error":"invalid_request"}`},
		{425, `{"error":"invalid_request"}`},
		{429, `{"error":"rate_limited"}`},
		{400, `not json BODY-SECRET`},
		{403, ``},
		{400, `{"error":""}`},
		{400, `{"message":"BODY-SECRET"}`},
		{201, `{"access_token":"a","expires_in":60}`},
		{204, ``},
		{307, ``},
	} {
		ep := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		})
		_, err := ep.Refresh(ctx, epToken)
		if !errors.Is(err, ErrLostResponse) || errors.Is(err, ErrDeadGrant) || errors.Is(err, ErrTokenStatus) {
			t.Errorf("%d %s: err = %v", c.status, c.body, err)
		}
		noToken(t, err)
	}
}

func TestHTTPEndpointUnusableOKIsLostResponse(t *testing.T) {
	for _, body := range []string{
		`not json BODY-SECRET`,
		`{}`,
		`{"access_token":"","expires_in":60}`,
		`{"access_token":"a"}`,
		`{"access_token":"a","expires_in":0}`,
		`{"access_token":"a","expires_in":"soon"}`,
	} {
		ep := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
		_, err := ep.Refresh(ctx, epToken)
		if !errors.Is(err, ErrLostResponse) {
			t.Errorf("%q: err = %v", body, err)
		}
		noToken(t, err)
	}
}

func TestHTTPEndpointSizeCap(t *testing.T) {
	big := `{"access_token":"a","expires_in":60,"pad":"` + strings.Repeat("x", maxTokenBody) + `"}`
	ep := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, big) })
	if _, err := ep.Refresh(ctx, epToken); !errors.Is(err, ErrLostResponse) {
		t.Errorf("200 over the cap: %v", err)
	}
	// an error body over the cap is never parsed
	big = `{"error":"invalid_grant","pad":"` + strings.Repeat("x", maxTokenBody) + `"}`
	ep = serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		_, _ = io.WriteString(w, big)
	})
	if _, err := ep.Refresh(ctx, epToken); !errors.Is(err, ErrLostResponse) || errors.Is(err, ErrDeadGrant) {
		t.Errorf("400 over the cap: %v", err)
	}
	// just under the cap is fine
	pad := maxTokenBody - len(`{"access_token":"a","expires_in":60,"pad":""}`) - 1
	ok := `{"access_token":"a","expires_in":60,"pad":"` + strings.Repeat("x", pad) + `"}`
	ep = serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, ok) })
	if _, err := ep.Refresh(ctx, epToken); err != nil {
		t.Errorf("just under the cap: %v", err)
	}
}

func TestHTTPEndpointConnectionDroppedAfterWrite(t *testing.T) {
	ep := serve(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		c, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			c.Close()
		}
	})
	_, err := ep.Refresh(ctx, epToken)
	if !errors.Is(err, ErrLostResponse) {
		t.Errorf("err = %v", err)
	}
	noToken(t, err)
}

func TestHTTPEndpointTimeoutAfterWrite(t *testing.T) {
	release := make(chan struct{})
	ep := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) })
	ep.Timeout = 150 * time.Millisecond
	_, err := ep.Refresh(ctx, epToken)
	if !errors.Is(err, ErrLostResponse) {
		t.Errorf("err = %v", err)
	}
}

func TestHTTPEndpointUnreachableIsNotLost(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens any more: the request is never written
	ep := &HTTPTokenEndpoint{URL: url}
	_, err := ep.Refresh(ctx, epToken)
	if !errors.Is(err, ErrTokenTransport) || errors.Is(err, ErrLostResponse) {
		t.Errorf("err = %v", err)
	}
	noToken(t, err)
}

func TestHTTPEndpointNoRedirect(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(target.Close)
	ep := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	})
	_, err := ep.Refresh(ctx, epToken)
	if !errors.Is(err, ErrLostResponse) || hits.Load() != 0 { // the token may have been used by the redirecting server
		t.Errorf("err = %v, hits = %d", err, hits.Load())
	}
	// an injected client cannot turn redirects back on
	ep.HTTP = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	if _, err := ep.Refresh(ctx, epToken); !errors.Is(err, ErrLostResponse) || hits.Load() != 0 {
		t.Errorf("injected client followed a redirect: %v %d", err, hits.Load())
	}
}

func TestHTTPEndpointRejectsEmptyToken(t *testing.T) {
	ep := &HTTPTokenEndpoint{URL: "http://127.0.0.1:1"}
	if _, err := ep.Refresh(ctx, ""); err == nil {
		t.Error("empty refresh token accepted")
	}
}

func TestRefreshErrorClass(t *testing.T) {
	for err, want := range map[error]string{
		ErrDeadGrant: "invalid_grant", ErrLostResponse: "lost_response",
		ErrTokenTransport: "transport", ErrTokenStatus: "status", errors.New("x"): "other",
	} {
		if got := RefreshErrorClass(err); got != want {
			t.Errorf("%v: %s want %s", err, got, want)
		}
	}
}
