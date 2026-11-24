package api

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/audit"
)

type fakeAudit struct {
	got    []audit.Record
	filter audit.Filter
	err    error
}

func (f *fakeAudit) Append(r audit.Record) error {
	if f.err != nil {
		return f.err
	}
	f.got = append(f.got, r)
	return nil
}

func (f *fakeAudit) Read(fl audit.Filter) (audit.Result, error) {
	f.filter = fl
	if f.err != nil {
		return audit.Result{}, f.err
	}
	return audit.Result{Records: append([]audit.Record{}, f.got...), Skipped: 2}, nil
}

const okAudit = `{"time":"2026-11-20T10:00:00Z","session_id":"s","tool_use_id":"t","tool":"Bash","cwd":"/w","decision":"deny","rules":[{"id":"r","decision":"deny"}],"reason":"x","input_sha256":"","summary":"git push -f"}`

func TestAuditAppend(t *testing.T) {
	fa := &fakeAudit{}
	h := NewHandler(newFake(), nil, "t", WithAudit(fa))

	if r := call(h, "POST", "/v1/audit", okAudit); r.code != 204 || r.body != "" {
		t.Fatalf("%d %q", r.code, r.body)
	}
	if len(fa.got) != 1 || fa.got[0].Decision != "deny" || fa.got[0].Summary != "git push -f" {
		t.Fatalf("stored %+v", fa.got)
	}

	bad := map[string]string{
		"not json":      `{`,
		"empty":         ``,
		"unknown field": strings.Replace(okAudit, `"tool":"Bash"`, `"tool":"Bash","extra":1`, 1),
		"trailing":      okAudit + `{}`,
		"bad decision":  strings.Replace(okAudit, `"deny","rules"`, `"maybe","rules"`, 1),
		"no time":       strings.Replace(okAudit, `"time":"2026-11-20T10:00:00Z",`, ``, 1),
		"bad time":      strings.Replace(okAudit, `2026-11-20T10:00:00Z`, `yesterday`, 1),
		"long summary":  strings.Replace(okAudit, `git push -f`, strings.Repeat("a", 600), 1),
	}
	for name, body := range bad {
		r := call(h, "POST", "/v1/audit", body)
		if r.code != 400 {
			t.Errorf("%s: status %d, body %s", name, r.code, r.body)
			continue
		}
		r.errMsg(t)
	}
	if len(fa.got) != 1 {
		t.Errorf("invalid records were stored: %d", len(fa.got))
	}

	huge := strings.Replace(okAudit, `"reason":"x"`, `"reason":"`+strings.Repeat("a", maxBody)+`"`, 1)
	if r := call(h, "POST", "/v1/audit", huge); r.code != 413 {
		t.Errorf("oversized body: %d", r.code)
	}

	fa.err = errors.New("disk full")
	if r := call(h, "POST", "/v1/audit", okAudit); r.code != 500 || !strings.Contains(r.errMsg(t), "disk full") {
		t.Errorf("append failure: %d %s", r.code, r.body)
	}
}

func TestAuditList(t *testing.T) {
	fa := &fakeAudit{}
	h := NewHandler(newFake(), nil, "t", WithAudit(fa))

	r := call(h, "GET", "/v1/audit", "")
	var res AuditResponse
	if err := json.Unmarshal([]byte(r.body), &res); err != nil || r.code != 200 || res.Skipped != 2 ||
		!strings.Contains(r.body, `"records":[]`) {
		t.Fatalf("%d %s (%v)", r.code, r.body, err)
	}
	if fa.filter.Limit != 100 {
		t.Errorf("default limit = %d", fa.filter.Limit)
	}

	before := time.Now()
	call(h, "GET", "/v1/audit?session=s1&decision=ask&since=1h&limit=7", "")
	f := fa.filter
	if f.Session != "s1" || f.Decision != "ask" || f.Limit != 7 ||
		f.Since.Before(before.Add(-time.Hour-time.Second)) || f.Since.After(time.Now().Add(-time.Hour+time.Second)) {
		t.Errorf("filter = %+v", f)
	}
	call(h, "GET", "/v1/audit?limit=99999", "")
	if fa.filter.Limit != 1000 {
		t.Errorf("limit cap = %d", fa.filter.Limit)
	}
	for _, q := range []string{"limit=0", "limit=x", "limit=-3", "since=soon", "since=-1h", "decision=maybe"} {
		if r := call(h, "GET", "/v1/audit?"+q, ""); r.code != 400 {
			t.Errorf("%s: %d", q, r.code)
		} else {
			r.errMsg(t)
		}
	}
	fa.err = errors.New("boom")
	if r := call(h, "GET", "/v1/audit", ""); r.code != 500 {
		t.Errorf("read failure: %d", r.code)
	}
}

func TestAuditNotConfigured(t *testing.T) {
	h := NewHandler(newFake(), nil, "t")
	for _, m := range []string{"GET", "POST"} {
		if r := call(h, m, "/v1/audit", okAudit); r.code != 501 {
			t.Errorf("%s: %d", m, r.code)
		}
	}
	if r := call(h, "DELETE", "/v1/audit", ""); r.code != 405 {
		t.Errorf("DELETE: %d", r.code)
	}
}

func TestAuditOverSocket(t *testing.T) {
	dir := shortDir(t)
	log, err := audit.Open(filepath.Join(dir, "audit"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	l, err := Listen(filepath.Join(dir, "s.sock"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, l, NewHandler(newFake(), nil, "t", WithAudit(log))) }()
	defer func() { stop(); <-done }()

	c := NewClient(filepath.Join(dir, "s.sock"))
	defer c.Close()
	now := time.Now()
	for i, d := range []string{"allow", "deny", "ask"} {
		rec := audit.Record{Time: now.Add(time.Duration(i) * time.Second), SessionID: "s" + d, Tool: "Bash", Decision: d}
		if err := c.Audit(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Audit(ctx, audit.Record{Decision: "deny"}); statusOf(err) != 400 {
		t.Errorf("invalid record: %v", err)
	}
	res, err := c.AuditList(ctx, AuditQuery{})
	if err != nil || len(res.Records) != 3 || res.Records[2].Decision != "ask" {
		t.Fatalf("%+v %v", res, err)
	}
	res, err = c.AuditList(ctx, AuditQuery{Decision: "deny", Since: time.Hour, Limit: 5})
	if err != nil || len(res.Records) != 1 || res.Records[0].SessionID != "sdeny" {
		t.Fatalf("%+v %v", res, err)
	}
}
