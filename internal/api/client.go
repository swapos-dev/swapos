package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"github.com/swapos-dev/swapos/internal/audit"
)

const maxResponse = 64 << 20

// Client talks to the daemon over its unix socket.
type Client struct {
	http *http.Client
}

// NewClient returns a client for the daemon listening on socketPath.
func NewClient(socketPath string) *Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
		DisableCompression: true,
	}
	return &Client{http: &http.Client{Transport: tr}}
}

// Close drops idle connections.
func (c *Client) Close() { c.http.CloseIdleConnections() }

// StatusError is a non-2xx answer from the daemon.
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string { return e.Message }

// do sends the request and returns the body of a 2xx response.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, body any) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	u := "http://swaposd" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		var e Error
		if json.Unmarshal(data, &e) != nil || e.Error == "" {
			e.Error = fmt.Sprintf("daemon answered %s", resp.Status)
		}
		return nil, &StatusError{Status: resp.StatusCode, Message: e.Error}
	}
	return data, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, q url.Values, body, out any) error {
	data, err := c.do(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

// Health returns the daemon's version.
func (c *Client) Health(ctx context.Context) (Health, error) {
	var h Health
	return h, c.doJSON(ctx, http.MethodGet, "/v1/health", nil, nil, &h)
}

// Submit queues a job.
func (c *Client) Submit(ctx context.Context, req SubmitRequest) (JobView, error) {
	var v JobView
	return v, c.doJSON(ctx, http.MethodPost, "/v1/jobs", nil, req, &v)
}

// List returns jobs in any of the given states (all if none).
func (c *Client) List(ctx context.Context, states ...string) ([]JobView, error) {
	q := url.Values{}
	for _, s := range states {
		q.Add("state", s)
	}
	var v []JobView
	return v, c.doJSON(ctx, http.MethodGet, "/v1/jobs", q, nil, &v)
}

// Get returns one job.
func (c *Client) Get(ctx context.Context, id string) (JobView, error) {
	var v JobView
	return v, c.doJSON(ctx, http.MethodGet, jobPath(id, ""), nil, nil, &v)
}

// Events returns a job's timeline.
func (c *Client) Events(ctx context.Context, id string) ([]EventView, error) {
	var v []EventView
	return v, c.doJSON(ctx, http.MethodGet, jobPath(id, "/events"), nil, nil, &v)
}

// Tree returns a job and its descendants.
func (c *Client) Tree(ctx context.Context, id string) (TreeNode, error) {
	var v TreeNode
	return v, c.doJSON(ctx, http.MethodGet, jobPath(id, "/tree"), nil, nil, &v)
}

// Logs returns the last lines of a job's transcript.
func (c *Client) Logs(ctx context.Context, id string, lines int) (string, error) {
	q := url.Values{}
	if lines > 0 {
		q.Set("lines", strconv.Itoa(lines))
	}
	data, err := c.do(ctx, http.MethodGet, jobPath(id, "/logs"), q, nil)
	return string(data), err
}

// Pause holds a job.
func (c *Client) Pause(ctx context.Context, id, reason string) (JobView, error) {
	return c.action(ctx, id, "pause", reason)
}

// Resume re-queues a paused job.
func (c *Client) Resume(ctx context.Context, id string) (JobView, error) {
	return c.action(ctx, id, "resume", "")
}

// Kill cancels a job.
func (c *Client) Kill(ctx context.Context, id, reason string) (JobView, error) {
	return c.action(ctx, id, "kill", reason)
}

// Retry re-queues a failed or cancelled job.
func (c *Client) Retry(ctx context.Context, id string) (JobView, error) {
	return c.action(ctx, id, "retry", "")
}

func (c *Client) action(ctx context.Context, id, verb, reason string) (JobView, error) {
	var v JobView
	return v, c.doJSON(ctx, http.MethodPost, jobPath(id, "/"+verb), nil, ActionRequest{Reason: reason}, &v)
}

// Audit appends one policy audit record.
func (c *Client) Audit(ctx context.Context, rec audit.Record) error {
	_, err := c.do(ctx, http.MethodPost, "/v1/audit", nil, rec)
	return err
}

// AuditList returns audit records, oldest first.
func (c *Client) AuditList(ctx context.Context, q AuditQuery) (AuditResponse, error) {
	v := url.Values{}
	if q.Session != "" {
		v.Set("session", q.Session)
	}
	if q.Decision != "" {
		v.Set("decision", q.Decision)
	}
	if q.Since > 0 {
		v.Set("since", q.Since.String())
	}
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	var out AuditResponse
	return out, c.doJSON(ctx, http.MethodGet, "/v1/audit", v, nil, &out)
}

func jobPath(id, suffix string) string { return "/v1/jobs/" + url.PathEscape(id) + suffix }
