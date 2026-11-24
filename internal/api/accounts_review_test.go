package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/job"
)

func TestUnlimitRoute(t *testing.T) {
	h, _, fa := poolHandler(t)
	if r := call(h, "POST", "/v1/accounts/main/unlimit", ""); r.code != 200 || len(fa.unlimited) != 1 {
		t.Fatalf("unlimit = %d %s", r.code, r.body)
	}
	if r := call(h, "POST", "/v1/accounts/nope/unlimit", ""); r.code != 404 {
		t.Fatalf("unlimit unknown = %d", r.code)
	}
	if r := call(h, "GET", "/v1/accounts/main/unlimit", ""); r.code != 405 {
		t.Fatalf("GET unlimit = %d", r.code)
	}
}

func TestUnexpectedErrorsShowNoDetail(t *testing.T) {
	var logs strings.Builder
	b, fa := newFake(), newFakeAccounts()
	b.add("j1", "", job.Running)
	h := NewHandler(b, nil, "test", WithAccounts(fa), WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	fa.err = errors.New("open /var/lib/swapos/accounts/main/.credentials.json: permission denied")
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/v1/accounts", ""},
		{"POST", "/v1/accounts/main/drain", ""},
		{"POST", "/v1/accounts/main/unlimit", ""},
		{"POST", "/v1/accounts/main/expires", `{"expires_at":"2026-12-18"}`},
		{"POST", "/v1/jobs/j1/switch", `{"account":"main"}`},
		{"GET", "/v1/policy/test", ""},
	} {
		r := call(h, c.method, c.path, c.body)
		if r.code != 500 || r.errMsg(t) != "internal error" || strings.Contains(r.body, "credentials") {
			t.Errorf("%s %s = %d %s", c.method, c.path, r.code, r.body)
		}
	}
	if !strings.Contains(logs.String(), "permission denied") {
		t.Errorf("the detail is not in the daemon log: %s", logs.String())
	}
	fa.err = fmt.Errorf("%w: usage refresh failed: unauthorized", ErrUpstream)
	if r := call(h, "POST", "/v1/accounts/main/refresh", ""); r.code != 502 || !strings.Contains(r.errMsg(t), "unauthorized") {
		t.Errorf("upstream = %d %s", r.code, r.body)
	}
}

type recAuditor struct {
	mu   sync.Mutex
	recs []audit.AccountRecord
	err  error
}

func (a *recAuditor) AppendAccount(r audit.AccountRecord) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.recs = append(a.recs, r)
	return a.err
}

func TestMutatingAccountRoutesAreAudited(t *testing.T) {
	b, fa, au := newFake(), newFakeAccounts(), &recAuditor{}
	b.add("j1", "", job.Running)
	h := NewHandler(b, nil, "test", WithAccounts(fa), WithAccountAudit(au))
	fa.refresh = &RetryError{After: time.Minute, Msg: "blocked"}
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/v1/accounts/main/drain", ""},
		{"POST", "/v1/accounts/main/undrain", ""},
		{"POST", "/v1/accounts/main/unlimit", ""},
		{"POST", "/v1/accounts/main/refresh", ""},
		{"POST", "/v1/accounts/main/expires", `{"expires_at":"bad"}`},
		{"POST", "/v1/accounts/nope/drain", ""},
		{"POST", "/v1/jobs/j1/switch", `{"account":"second","strategy":"best"}`},
		{"GET", "/v1/accounts", ""},
		{"GET", "/v1/policy/test", ""},
		{"POST", "/v1/jobs/j1/pause", ""},
	} {
		call(h, c.method, c.path, c.body)
	}
	type want struct {
		route, account, job, result string
		status                      int
	}
	wants := []want{
		{"POST /v1/accounts/{name}/drain", "main", "", "ok", 200},
		{"POST /v1/accounts/{name}/undrain", "main", "", "ok", 200},
		{"POST /v1/accounts/{name}/unlimit", "main", "", "ok", 200},
		{"POST /v1/accounts/{name}/refresh", "main", "", "error", 429},
		{"POST /v1/accounts/{name}/expires", "main", "", "error", 400},
		{"POST /v1/accounts/{name}/drain", "nope", "", "error", 404},
		{"POST /v1/jobs/{id}/switch", "", "j1", "ok", 200},
	}
	if len(au.recs) != len(wants) {
		t.Fatalf("%d records, want %d (reads and job routes are not audited): %+v", len(au.recs), len(wants), au.recs)
	}
	for i, w := range wants {
		g := au.recs[i]
		if g.Route != w.route || g.Account != w.account || g.Job != w.job || g.Result != w.result || g.Status != w.status ||
			g.Time.IsZero() || g.PeerUID != -1 || g.PeerPID != -1 {
			t.Errorf("record %d = %+v, want %+v (no peer on a test server)", i, g, w)
		}
	}
	if d := au.recs[6].Detail; !strings.Contains(d, `account="second"`) || !strings.Contains(d, `strategy="best"`) {
		t.Errorf("switch detail = %q", d)
	}
	// a failing audit write does not change the answer
	au.err = errors.New("disk full")
	if r := call(h, "POST", "/v1/accounts/main/drain", ""); r.code != 200 {
		t.Errorf("drain with a failing audit = %d", r.code)
	}
}

func TestAuditRecordsThePeer(t *testing.T) {
	ctx := context.Background()
	dir := shortDir(t)
	b, fa := newFake(), newFakeAccounts()
	log, err := audit.OpenAccounts(filepath.Join(dir, "audit"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	sock := filepath.Join(dir, "run", "s.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	sctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Serve(sctx, l, NewHandler(b, nil, "test", WithAccounts(fa), WithAccountAudit(log))) }()
	defer func() {
		stop()
		<-done
	}()
	c := NewClient(sock)
	defer c.Close()
	if _, err := c.Drain(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "audit", audit.AccountsFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rec audit.AccountRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	if rec.PeerUID != int64(os.Getuid()) || rec.PeerPID != int64(os.Getpid()) || rec.Account != "main" || rec.Result != "ok" {
		t.Fatalf("record = %+v, want uid %d pid %d", rec, os.Getuid(), os.Getpid())
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("audit file: %v %v", fi, err)
	}
}
