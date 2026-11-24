package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
	"github.com/swapos-dev/swapos/internal/job"
)

// fakeAccounts is an Accounts over a small in-memory table.
type fakeAccounts struct {
	mu        sync.Mutex
	rows      map[string]*AccountView
	err       error // returned by the next call of any method
	prefer    [][3]string
	unlimited []string
	expires   map[string]string
	refresh   error
	lastTest  PolicyQuery
}

func newFakeAccounts() *fakeAccounts {
	p := 1
	return &fakeAccounts{
		rows: map[string]*AccountView{
			"main":   {Name: "main", Kind: "subscription", Priority: &p, Eligible: true, Usage: map[string]WindowView{"5h": {UsedPct: 12}}},
			"second": {Name: "second", Kind: "subscription", Eligible: true},
		},
		expires: map[string]string{},
	}
}

func (f *fakeAccounts) check(name string) error {
	if f.err != nil {
		return f.err
	}
	if name != "" && f.rows[name] == nil {
		return fmt.Errorf("%w: %q", ErrUnknownAccount, name)
	}
	return nil
}

func (f *fakeAccounts) Accounts(context.Context) ([]AccountView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	var out []AccountView
	for _, n := range []string{"main", "second"} {
		if r := f.rows[n]; r != nil {
			out = append(out, *r)
		}
	}
	return out, nil
}

func (f *fakeAccounts) Drain(_ context.Context, n string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(n); err != nil {
		return err
	}
	f.rows[n].Drained, f.rows[n].Eligible = true, false
	return nil
}

func (f *fakeAccounts) Undrain(_ context.Context, n string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(n); err != nil {
		return err
	}
	f.rows[n].Drained, f.rows[n].Eligible = false, true
	return nil
}

func (f *fakeAccounts) ReloginDone(_ context.Context, n string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(n); err != nil {
		return err
	}
	f.rows[n].Relogin = false
	return nil
}

func (f *fakeAccounts) Unlimit(_ context.Context, n string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(n); err != nil {
		return err
	}
	f.rows[n].LimitedUntil = time.Time{}
	f.unlimited = append(f.unlimited, n)
	return nil
}

func (f *fakeAccounts) Refresh(_ context.Context, n string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(n); err != nil {
		return err
	}
	return f.refresh
}

func (f *fakeAccounts) SetExpires(_ context.Context, n, v string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(n); err != nil {
		return err
	}
	if v == "bad" {
		return fmt.Errorf("%w: expires_at %q", ErrInvalid, v)
	}
	f.expires[n] = v
	return nil
}

func (f *fakeAccounts) Prefer(_ context.Context, id, a, s string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(a); err != nil {
		return err
	}
	f.prefer = append(f.prefer, [3]string{id, a, s})
	return nil
}

func (f *fakeAccounts) PolicyTest(_ context.Context, q PolicyQuery) (PolicyTestResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastTest = q
	if f.err != nil {
		return PolicyTestResponse{}, f.err
	}
	return PolicyTestResponse{Project: q.Project, Picked: "main", Reason: "ok", Accounts: []PolicyAccount{{Account: "main", Eligible: true, Picked: true}}}, nil
}

func poolHandler(t *testing.T) (http.Handler, *fakeBackend, *fakeAccounts) {
	t.Helper()
	b, fa := newFake(), newFakeAccounts()
	b.add("j1", "", job.Running)
	b.add("done", "", job.Done)
	return NewHandler(b, nil, "test", WithAccounts(fa)), b, fa
}

func TestAccountsRoutes(t *testing.T) {
	h, _, _ := poolHandler(t)
	r := call(h, "GET", "/v1/accounts", "")
	if r.code != 200 {
		t.Fatalf("list = %d %s", r.code, r.body)
	}
	var rows []AccountView
	if err := json.Unmarshal([]byte(r.body), &rows); err != nil || len(rows) != 2 || rows[0].Name != "main" || rows[0].Usage["5h"].UsedPct != 12 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	for _, c := range []struct{ path, field string }{
		{"/v1/accounts/main/drain", `"drained":true`},
		{"/v1/accounts/main/undrain", `"drained":false`},
		{"/v1/accounts/main/refresh", `"name":"main"`},
	} {
		r := call(h, "POST", c.path, "")
		if r.code != 200 || !strings.Contains(r.body, c.field) {
			t.Fatalf("%s = %d %s", c.path, r.code, r.body)
		}
	}
	r = call(h, "POST", "/v1/accounts/second/expires", `{"expires_at":"2026-12-18"}`)
	if r.code != 200 || !strings.Contains(r.body, `"name":"second"`) {
		t.Fatalf("expires = %d %s", r.code, r.body)
	}
}

func TestAccountsErrors(t *testing.T) {
	h, _, fa := poolHandler(t)
	for _, c := range []struct {
		method, path, body string
		code               int
	}{
		{"POST", "/v1/accounts/nope/drain", "", 404},
		{"POST", "/v1/accounts/nope/undrain", "", 404},
		{"POST", "/v1/accounts/nope/refresh", "", 404},
		{"POST", "/v1/accounts/nope/expires", `{"expires_at":"2026-12-18"}`, 404},
		{"POST", "/v1/accounts/Bad_Name/drain", "", 400},
		{"POST", "/v1/accounts/..%2Fx/drain", "", 400},
		{"POST", "/v1/accounts/main/expires", `{"expires_at":"bad"}`, 400},
		{"POST", "/v1/accounts/main/expires", `{"expires_at":"x","extra":1}`, 400},
		{"POST", "/v1/accounts/main/expires", ``, 400},
		{"GET", "/v1/accounts/main/drain", "", 405},
		{"POST", "/v1/accounts", "", 405},
		{"GET", "/v1/policy/test?project=relative", "", 400},
		{"GET", "/v1/policy/test?long=maybe", "", 400},
	} {
		if r := call(h, c.method, c.path, c.body); r.code != c.code {
			t.Errorf("%s %s = %d %s, want %d", c.method, c.path, r.code, r.body, c.code)
		} else {
			r.errMsg(t)
		}
	}
	fa.refresh = errors.New("boom")
	if r := call(h, "POST", "/v1/accounts/main/refresh", ""); r.code != 500 {
		t.Errorf("refresh error = %d", r.code)
	}
	fa.err = fmt.Errorf("%w: a poll is in flight", ErrConflict)
	if r := call(h, "GET", "/v1/accounts", ""); r.code != 409 {
		t.Errorf("conflict = %d", r.code)
	}
	fa.err = ErrUnavailable
	if r := call(h, "GET", "/v1/accounts", ""); r.code != 501 {
		t.Errorf("unavailable = %d", r.code)
	}
}

func TestRefreshBlockedIs429WithRetryAfter(t *testing.T) {
	h, _, fa := poolHandler(t)
	fa.refresh = &RetryError{After: 90*time.Second + 400*time.Millisecond, Msg: "usage polling blocked until later"}
	r := call(h, "POST", "/v1/accounts/main/refresh", "")
	if r.code != 429 || r.hdr.Get("Retry-After") != "91" {
		t.Fatalf("refresh = %d, Retry-After %q, %s", r.code, r.hdr.Get("Retry-After"), r.body)
	}
	var e Error
	if err := json.Unmarshal([]byte(r.body), &e); err != nil || e.RetryAfter != 91 || e.Error == "" {
		t.Fatalf("body = %s", r.body)
	}
	fa.refresh = &RetryError{After: 0, Msg: "soon"}
	if r := call(h, "POST", "/v1/accounts/main/refresh", ""); r.hdr.Get("Retry-After") != "1" {
		t.Fatalf("Retry-After = %q, want at least 1", r.hdr.Get("Retry-After"))
	}
}

func TestStaticModeAnswers501(t *testing.T) {
	b := newFake()
	b.add("j1", "", job.Running)
	h := NewHandler(b, nil, "test") // no WithAccounts
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/v1/accounts", ""},
		{"POST", "/v1/accounts/main/drain", ""},
		{"POST", "/v1/accounts/main/undrain", ""},
		{"POST", "/v1/accounts/main/refresh", ""},
		{"POST", "/v1/accounts/main/expires", `{"expires_at":"2026-12-18"}`},
		{"POST", "/v1/jobs/j1/switch", `{"account":"main"}`},
		{"GET", "/v1/policy/test", ""},
	} {
		r := call(h, c.method, c.path, c.body)
		if r.code != 501 || !strings.Contains(r.errMsg(t), "accounts_file") {
			t.Errorf("%s %s = %d %s", c.method, c.path, r.code, r.body)
		}
	}
}

func TestSwitchRoute(t *testing.T) {
	h, _, fa := poolHandler(t)
	r := call(h, "POST", "/v1/jobs/j1/switch", `{"account":"second","strategy":"best"}`)
	if r.code != 200 {
		t.Fatalf("switch = %d %s", r.code, r.body)
	}
	var sr SwitchResponse
	if err := json.Unmarshal([]byte(r.body), &sr); err != nil || sr.Job.ID != "j1" || sr.Account != "second" ||
		sr.Strategy != "best" || !strings.Contains(sr.Applies, "next start or resume") {
		t.Fatalf("response = %+v, %v", sr, err)
	}
	if len(fa.prefer) != 1 || fa.prefer[0] != [3]string{"j1", "second", "best"} {
		t.Fatalf("prefer = %v", fa.prefer)
	}
	// an empty body lets the policy choose (clears an earlier request)
	if r := call(h, "POST", "/v1/jobs/j1/switch", ``); r.code != 200 || fa.prefer[1] != [3]string{"j1", "", ""} {
		t.Fatalf("empty switch = %d %s %v", r.code, r.body, fa.prefer)
	}
	for _, c := range []struct {
		path, body string
		code       int
	}{
		{"/v1/jobs/nope/switch", `{"account":"main"}`, 404},
		{"/v1/jobs/j1/switch", `{"account":"nope"}`, 404},
		{"/v1/jobs/j1/switch", `{"account":"Bad Name"}`, 400},
		{"/v1/jobs/j1/switch", `{"account":"main","x":1}`, 400},
		{"/v1/jobs/.hidden/switch", `{}`, 400},
		{"/v1/jobs/done/switch", `{"account":"main"}`, 409},
	} {
		if r := call(h, "POST", c.path, c.body); r.code != c.code {
			t.Errorf("POST %s %s = %d %s, want %d", c.path, c.body, r.code, r.body, c.code)
		}
	}
}

func TestPolicyTestRoute(t *testing.T) {
	h, _, fa := poolHandler(t)
	r := call(h, "GET", "/v1/policy/test?project=/work/x&model=claude-opus-5-5&long=true", "")
	if r.code != 200 {
		t.Fatalf("policy test = %d %s", r.code, r.body)
	}
	if fa.lastTest != (PolicyQuery{Project: "/work/x", Model: "claude-opus-5-5", Long: true}) {
		t.Fatalf("query = %+v", fa.lastTest)
	}
	var out PolicyTestResponse
	if err := json.Unmarshal([]byte(r.body), &out); err != nil || out.Picked != "main" {
		t.Fatalf("body = %s, %v", r.body, err)
	}
	if r := call(h, "GET", "/v1/policy/test", ""); r.code != 200 || fa.lastTest != (PolicyQuery{}) {
		t.Fatalf("bare policy test = %d, %+v", r.code, fa.lastTest)
	}
	fa.err = errors.New("boom")
	if r := call(h, "GET", "/v1/policy/test", ""); r.code != 500 {
		t.Fatalf("error = %d", r.code)
	}
}

func TestNewPolicyTest(t *testing.T) {
	lines := []account.Line{
		{Account: "a", Eligible: true, Picked: true, Scores: []account.Score{{Strategy: "best", Value: -80, Known: true, Note: "80% free"}}},
		{Account: "b", Reasons: []string{"drained manually"}, Trigger: account.TriggerResult{Leave: true, Hard: true, Trigger: account.TriggerLimitHit, Reason: "limit hit"}},
	}
	got := NewPolicyTest(PolicyQuery{Project: "/p", Model: "m", Long: true},
		account.Decision{Account: "a", Reason: "a chosen by best", Chain: []string{"best"}}, lines)
	if got.Picked != "a" || got.Wait || got.Project != "/p" || !got.Long || len(got.Accounts) != 2 {
		t.Fatalf("got = %+v", got)
	}
	if s := got.Accounts[0].Scores; len(s) != 1 || s[0].Strategy != "best" || !s[0].Known {
		t.Fatalf("scores = %+v", s)
	}
	b := got.Accounts[1]
	if b.Trigger != "limit_hit" || !b.TriggerHard || b.TriggerReason != "limit hit" || b.Eligible {
		t.Fatalf("b = %+v", b)
	}
	if got.String() != "a (a chosen by best)" {
		t.Fatalf("String = %q", got.String())
	}
	w := NewPolicyTest(PolicyQuery{}, account.Decision{Wait: true, Reason: "no eligible account"}, nil)
	if !w.Wait || w.String() != "wait: no eligible account" {
		t.Fatalf("wait = %+v / %q", w, w.String())
	}
}

// The account routes go through the same peer-checked socket as the job routes
// (see listen_test.go for the uid rule itself); the client turns a 429 into a
// StatusError with RetryAfter.
func TestAccountsOverSocket(t *testing.T) {
	ctx := context.Background()
	dir := shortDir(t)
	b, fa := newFake(), newFakeAccounts()
	b.add("j1", "", job.Running)
	sock := filepath.Join(dir, "run", "s.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	sctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Serve(sctx, l, NewHandler(b, nil, "test", WithAccounts(fa))) }()
	defer func() {
		stop()
		<-done
	}()
	c := NewClient(sock)
	defer c.Close()

	rows, err := c.Accounts(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("Accounts = %+v, %v", rows, err)
	}
	if v, err := c.Drain(ctx, "main"); err != nil || !v.Drained {
		t.Fatalf("Drain = %+v, %v", v, err)
	}
	if v, err := c.Undrain(ctx, "main"); err != nil || v.Drained {
		t.Fatalf("Undrain = %+v, %v", v, err)
	}
	if _, err := c.SetExpires(ctx, "main", "2026-12-18"); err != nil || fa.expires["main"] != "2026-12-18" {
		t.Fatalf("SetExpires: %v %v", err, fa.expires)
	}
	if _, err := c.RefreshAccount(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	fa.refresh = &RetryError{After: 2 * time.Minute, Msg: "blocked"}
	_, err = c.RefreshAccount(ctx, "main")
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 429 || se.RetryAfter != 2*time.Minute {
		t.Fatalf("blocked refresh err = %v", err)
	}
	if _, err := c.Drain(ctx, "nope"); statusOf(err) != 404 {
		t.Fatalf("Drain(nope) = %v", err)
	}
	sw, err := c.Switch(ctx, "j1", SwitchRequest{Account: "second"})
	if err != nil || sw.Account != "second" || sw.Job.ID != "j1" {
		t.Fatalf("Switch = %+v, %v", sw, err)
	}
	pt, err := c.PolicyTest(ctx, PolicyQuery{Project: "/w", Model: "m", Long: true})
	if err != nil || pt.Picked != "main" || fa.lastTest.Project != "/w" || !fa.lastTest.Long {
		t.Fatalf("PolicyTest = %+v, %v (query %+v)", pt, err, fa.lastTest)
	}
}
