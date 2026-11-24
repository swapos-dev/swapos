package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

var tNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func ptr(i int) *int { return &i }

func sampleRows() []api.AccountView {
	return []api.AccountView{
		{
			Name: "main", Kind: "subscription", Priority: ptr(1), Running: 2, Eligible: true,
			Usage: map[string]api.WindowView{
				"5h":            {UsedPct: 42.4, ResetsAt: tNow.Add(1*time.Hour + 58*time.Minute)},
				"weekly":        {UsedPct: 71, ResetsAt: tNow.Add(75 * time.Hour)},
				"weekly:opus":   {UsedPct: 31},
				"weekly:sonnet": {UsedPct: 4.6},
			},
			ExpiresAt: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC), RefreshEnabled: true,
			TokenExpiresAt: tNow.Add(3 * time.Hour),
		},
		{
			Name: "second", Kind: "subscription", Priority: ptr(2), Drained: true, RefreshEnabled: true,
			TokenExpiresAt: tNow.Add(12 * time.Minute),
			Usage:          map[string]api.WindowView{"5h": {UsedPct: 10, ResetsAt: tNow.Add(30 * time.Minute)}, "weekly": {UsedPct: 20}},
			Reason:         "drained manually",
		},
		{
			Name: "limited", Kind: "subscription", LimitedUntil: tNow.Add(2 * time.Hour),
			Usage:  map[string]api.WindowView{"5h": {UsedPct: 100, ResetsAt: tNow.Add(2 * time.Hour)}},
			Reason: "limit hit, limited until 2026-12-01T14:00:00Z",
		},
		{
			Name: "fresh", Kind: "api_key", Poll: api.PollView{LastError: "unauthorized"},
			Reason: "api_key account and allow_paid is false",
		},
		{Name: "broken", Kind: "subscription", Unavailable: true, Relogin: true, RefreshEnabled: true, Reason: "credentials unavailable until 2026-12-01T12:05:00Z"},
		{Name: "old", Kind: "subscription", ExpiresAt: tNow.Add(-time.Hour), RefreshEnabled: true, Reason: "expired"},
	}
}

func TestTokenState(t *testing.T) {
	for _, c := range []struct {
		v    api.AccountView
		want string
	}{
		{api.AccountView{Kind: "subscription", RefreshEnabled: true, Relogin: true}, "relogin required"},
		{api.AccountView{Kind: "subscription", Relogin: true}, "relogin required"},
		{api.AccountView{Kind: "subscription"}, "refresh off"},
		{api.AccountView{Kind: "api_key"}, "-"},
		{api.AccountView{Kind: "subscription", RefreshEnabled: true, Refreshing: true}, "refreshing"},
		{api.AccountView{Kind: "subscription", RefreshEnabled: true}, "-"},
		{api.AccountView{Kind: "subscription", RefreshEnabled: true, TokenExpiresAt: tNow.Add(2 * time.Hour)}, "ok"},
		{api.AccountView{Kind: "subscription", RefreshEnabled: true, TokenExpiresAt: tNow.Add(15 * time.Minute)}, "expires in 15 min"},
		{api.AccountView{Kind: "subscription", RefreshEnabled: true, TokenExpiresAt: tNow.Add(3 * time.Minute)}, "expires in 3 min"},
		{api.AccountView{Kind: "subscription", RefreshEnabled: true, TokenExpiresAt: tNow.Add(-time.Minute)}, "expired"},
		{api.AccountView{Kind: "subscription", RefreshEnabled: true, Running: 1, TokenExpiresAt: tNow.Add(-time.Minute)}, "ok"},
	} {
		if got := tokenState(c.v, tNow); got != c.want {
			t.Errorf("%+v: %q, want %q", c.v, got, c.want)
		}
	}
}

func TestAccountTableGolden(t *testing.T) {
	var buf bytes.Buffer
	printAccounts(&buf, sampleRows(), tNow)
	golden := filepath.Join("testdata", "account_ls.golden")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if buf.String() != string(want) {
		t.Fatalf("table differs from %s (run with -update after checking):\n--- got\n%s--- want\n%s", golden, buf.String(), want)
	}
}

func TestAccountHelpers(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "0m", 44 * time.Minute: "44m", time.Hour + 58*time.Minute: "1h58m", 5 * time.Hour: "5h00m",
		75 * time.Hour: "3d3h", 24 * time.Hour: "1d0h",
	} {
		if got := shortDur(d); got != want {
			t.Errorf("shortDur(%v) = %q, want %q", d, got, want)
		}
	}
	if got := modelWeekly(nil); got != "-" {
		t.Errorf("modelWeekly(nil) = %q", got)
	}
	if got := resets(map[string]api.WindowView{"5h": {ResetsAt: tNow.Add(-time.Minute)}}, tNow); got != "-" {
		t.Errorf("past reset shown: %q", got)
	}
	if got := expiresText(time.Time{}); !strings.Contains(got, "not set") {
		t.Errorf("expiresText = %q", got)
	}
	if got := joinNonEmpty("; ", "", "a", "", "b"); got != "a; b" {
		t.Errorf("joinNonEmpty = %q", got)
	}
}

// cliAccounts is a canned api.Accounts.
type cliAccounts struct {
	mu      sync.Mutex
	rows    map[string]*api.AccountView
	order   []string
	retry   map[string]time.Duration // refresh answers 429 for these
	unavail bool                     // refresh answers 501
	prefer  [][3]string
	expires map[string]string
	// unlimited lists the accounts unlimit was called for.
	unlimited []string
	// reloginDone lists the accounts relogin-done was called for.
	reloginDone []string
	policy      api.PolicyTestResponse
}

func newCLIAccounts() *cliAccounts {
	f := &cliAccounts{rows: map[string]*api.AccountView{}, retry: map[string]time.Duration{}, expires: map[string]string{}}
	for _, r := range sampleRows()[:2] {
		r := r
		f.rows[r.Name] = &r
		f.order = append(f.order, r.Name)
	}
	f.policy = api.PolicyTestResponse{Picked: "main", Reason: "main chosen by best", Chain: []string{"best"},
		Accounts: []api.PolicyAccount{{Account: "main", Eligible: true, Picked: true, Scores: []api.PolicyScore{{Strategy: "best", Value: -58, Known: true}}}}}
	return f
}

func (f *cliAccounts) known(n string) error {
	if f.rows[n] == nil {
		return fmt.Errorf("%w: %q", api.ErrUnknownAccount, n)
	}
	return nil
}

func (f *cliAccounts) Accounts(context.Context) ([]api.AccountView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []api.AccountView
	for _, n := range f.order {
		out = append(out, *f.rows[n])
	}
	return out, nil
}

func (f *cliAccounts) Drain(_ context.Context, n string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.known(n); err != nil {
		return err
	}
	f.rows[n].Drained, f.rows[n].Eligible = true, false
	return nil
}

func (f *cliAccounts) Undrain(_ context.Context, n string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.known(n); err != nil {
		return err
	}
	f.rows[n].Drained, f.rows[n].Eligible = false, true
	return nil
}

func (f *cliAccounts) ReloginDone(_ context.Context, n string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.known(n); err != nil {
		return err
	}
	f.rows[n].Relogin = false
	f.reloginDone = append(f.reloginDone, n)
	return nil
}

func (f *cliAccounts) Unlimit(_ context.Context, n string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.known(n); err != nil {
		return err
	}
	f.rows[n].LimitedUntil = time.Time{}
	f.unlimited = append(f.unlimited, n)
	return nil
}

func (f *cliAccounts) Refresh(_ context.Context, n string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unavail {
		return api.ErrUnavailable
	}
	if d := f.retry[n]; d > 0 {
		return &api.RetryError{After: d, Msg: "usage polling blocked"}
	}
	f.rows[n].Usage = map[string]api.WindowView{"5h": {UsedPct: 77}}
	return f.known(n)
}

func (f *cliAccounts) SetExpires(_ context.Context, n, v string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.known(n); err != nil {
		return err
	}
	if v == "bad" {
		return fmt.Errorf("%w: expires_at %q", api.ErrInvalid, v)
	}
	f.expires[n] = v
	f.rows[n].ExpiresAt = time.Time{}
	if t, err := time.Parse("2006-01-02", v); err == nil {
		f.rows[n].ExpiresAt = t
	}
	return nil
}

func (f *cliAccounts) Prefer(_ context.Context, id, a, s string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a != "" {
		if err := f.known(a); err != nil {
			return err
		}
	}
	f.prefer = append(f.prefer, [3]string{id, a, s})
	return nil
}

func (f *cliAccounts) PolicyTest(context.Context, api.PolicyQuery) (api.PolicyTestResponse, error) {
	return f.policy, nil
}

// cliDaemon serves the job API over a real socket; acc may be nil (static mode).
func cliDaemon(t *testing.T, acc api.Accounts) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "swcli")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	st, err := job.Open(filepath.Join(dir, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sup := supervisor.New(supervisor.DefaultConfig(), st, clock.NewFake(time.Unix(1_800_000_000, 0).UTC()), cliProbe{}, cliRuntime{}, nil)
	if _, err := sup.SubmitWithSpec(context.Background(), supervisor.Spec{ID: "j1"}, job.RunSpec{Dir: "/w", Prompt: "p"}); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "d.sock")
	l, err := api.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	var opts []api.Option
	if acc != nil {
		opts = append(opts, api.WithAccounts(acc))
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- api.Serve(ctx, l, api.NewHandler(api.Combine(sup, st), nil, "t", opts...)) }()
	t.Cleanup(func() { stop(); <-done })
	return sock
}

func acct(t *testing.T, sock string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	rc := runAccount(append(args, "--socket", sock), &out, &errb)
	return rc, out.String(), errb.String()
}

func TestAccountCLI(t *testing.T) {
	fa := newCLIAccounts()
	sock := cliDaemon(t, fa)

	rc, out, errs := acct(t, sock, "ls")
	if rc != 0 || errs != "" || !strings.HasPrefix(out, "NAME") || !strings.Contains(out, "main") || !strings.Contains(out, "drained") {
		t.Fatalf("ls rc=%d out=%q err=%q", rc, out, errs)
	}
	rc, out, _ = acct(t, sock, "ls", "--json")
	var rows []api.AccountView
	if rc != 0 || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 2 {
		t.Fatalf("ls --json rc=%d out=%q", rc, out)
	}

	rc, out, _ = acct(t, sock, "drain", "main")
	if rc != 0 || !strings.Contains(out, "main: drained") {
		t.Fatalf("drain rc=%d out=%q", rc, out)
	}
	rc, out, _ = acct(t, sock, "undrain", "main")
	if rc != 0 || !strings.Contains(out, "main: undrained (ok)") {
		t.Fatalf("undrain rc=%d out=%q", rc, out)
	}
	rc, out, _ = acct(t, sock, "unlimit", "main")
	if rc != 0 || !strings.Contains(out, "main: limit hold dropped") || len(fa.unlimited) != 1 {
		t.Fatalf("unlimit rc=%d out=%q", rc, out)
	}
	if rc, _, errs = acct(t, sock, "unlimit", "nope"); rc != 1 || !strings.Contains(errs, "unknown account") {
		t.Fatalf("unlimit unknown rc=%d err=%q", rc, errs)
	}
	fa.rows["main"].Relogin = true
	rc, out, _ = acct(t, sock, "relogin-done", "main")
	if rc != 0 || !strings.Contains(out, "main: relogin mark cleared") || len(fa.reloginDone) != 1 {
		t.Fatalf("relogin-done rc=%d out=%q", rc, out)
	}
	if rc, _, errs = acct(t, sock, "relogin-done", "nope"); rc != 1 || !strings.Contains(errs, "unknown account") {
		t.Fatalf("relogin-done unknown rc=%d err=%q", rc, errs)
	}
	if rc, _, _ = acct(t, sock, "relogin-done"); rc != 2 {
		t.Fatalf("relogin-done without a name rc=%d", rc)
	}
	rc, out, _ = acct(t, sock, "set", "second", "--expires", "2026-12-18")
	if rc != 0 || !strings.Contains(out, "second: expires 2026-12-18T00:00:00Z") || fa.expires["second"] != "2026-12-18" {
		t.Fatalf("set rc=%d out=%q %v", rc, out, fa.expires)
	}
	rc, out, _ = acct(t, sock, "set", "--expires", "none", "second") // flags and name in either order
	if rc != 0 || !strings.Contains(out, "not set") {
		t.Fatalf("set none rc=%d out=%q", rc, out)
	}

	// --refresh: a blocked account is reported and the table still prints
	fa.retry["second"] = 3 * time.Minute
	rc, out, errs = acct(t, sock, "ls", "--refresh")
	if rc != 0 || !strings.Contains(errs, "second: usage polling blocked (try again in 3m0s)") || !strings.Contains(out, "77%") {
		t.Fatalf("ls --refresh rc=%d out=%q err=%q", rc, out, errs)
	}
	fa.unavail = true
	if rc, _, errs = acct(t, sock, "ls", "--refresh"); rc != 1 || !strings.Contains(errs, "not available") {
		t.Fatalf("ls --refresh without usage source rc=%d err=%q", rc, errs)
	}

	// daemon-side errors
	if rc, _, errs = acct(t, sock, "drain", "nope"); rc != 1 || !strings.Contains(errs, "unknown account") {
		t.Fatalf("drain unknown rc=%d err=%q", rc, errs)
	}
	if rc, _, errs = acct(t, sock, "set", "main", "--expires", "bad"); rc != 1 || !strings.Contains(errs, "expires_at") {
		t.Fatalf("set bad rc=%d err=%q", rc, errs)
	}
}

func TestAccountCLIUsageErrors(t *testing.T) {
	for name, args := range map[string][]string{
		"no args":          {},
		"unknown verb":     {"frobnicate"},
		"drain no name":    {"drain"},
		"drain two names":  {"drain", "a", "b"},
		"undrain no name":  {"undrain"},
		"unlimit no name":  {"unlimit"},
		"set no name":      {"set", "--expires", "2026-12-18"},
		"set no flag":      {"set", "main"},
		"ls extra arg":     {"ls", "main"},
		"bad flag":         {"ls", "--nope"},
		"set expires only": {"set", "--expires"},
	} {
		var out, errb bytes.Buffer
		if rc := runAccount(args, &out, &errb); rc != 2 {
			t.Errorf("%s: rc=%d out=%q err=%q", name, rc, out.String(), errb.String())
		}
	}
	var out, errb bytes.Buffer
	if rc := runAccount([]string{"help"}, &out, &errb); rc != 0 || !strings.Contains(out.String(), "swapos account ls") {
		t.Errorf("help rc=%d %q", rc, out.String())
	}
	if rc := runAccount([]string{"ls", "-h"}, &out, &errb); rc != 0 {
		t.Errorf("ls -h rc=%d", rc)
	}
}

func TestAccountCLIStaticMode(t *testing.T) {
	sock := cliDaemon(t, nil)
	for _, args := range [][]string{{"ls"}, {"drain", "main"}, {"set", "main", "--expires", "2026-12-18"}} {
		rc, _, errs := acct(t, sock, args...)
		if rc != 1 || !strings.Contains(errs, "accounts_file") {
			t.Errorf("%v: rc=%d err=%q", args, rc, errs)
		}
	}
}

func TestAccountCLIDaemonDown(t *testing.T) {
	rc, _, errs := acct(t, filepath.Join(t.TempDir(), "none.sock"), "ls")
	if rc != 1 || !strings.Contains(errs, "cannot reach the daemon") {
		t.Fatalf("rc=%d err=%q", rc, errs)
	}
}

func TestSwitchCLI(t *testing.T) {
	fa := newCLIAccounts()
	sock := cliDaemon(t, fa)
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		rc := runSwitch(append(args, "--socket", sock), &out, &errb)
		return rc, out.String(), errb.String()
	}
	rc, out, _ := run("j1", "second")
	if rc != 0 || !strings.Contains(out, "j1: next start uses account second") || !strings.Contains(out, "applies at the job's next start or resume") {
		t.Fatalf("switch rc=%d out=%q", rc, out)
	}
	rc, out, _ = run("j1", "--strategy", "reset-soonest:weekly,best")
	if rc != 0 || !strings.Contains(out, "picked with strategy reset-soonest:weekly,best") {
		t.Fatalf("switch strategy rc=%d out=%q", rc, out)
	}
	rc, out, _ = run("j1")
	if rc != 0 || !strings.Contains(out, "manual request cleared") || strings.Contains(out, "applies") {
		t.Fatalf("switch clear rc=%d out=%q", rc, out)
	}
	want := [][3]string{{"j1", "second", ""}, {"j1", "", "reset-soonest:weekly,best"}, {"j1", "", ""}}
	if fmt.Sprint(fa.prefer) != fmt.Sprint(want) {
		t.Fatalf("prefer = %v", fa.prefer)
	}
	if rc, _, errs := run("j1", "nope"); rc != 1 || !strings.Contains(errs, "unknown account") {
		t.Fatalf("unknown account rc=%d err=%q", rc, errs)
	}
	if rc, _, errs := run("nojob", "main"); rc != 1 || !strings.Contains(errs, "not found") {
		t.Fatalf("unknown job rc=%d err=%q", rc, errs)
	}
	for name, args := range map[string][]string{"no job": {}, "too many": {"j1", "a", "b"}, "bad flag": {"j1", "--zzz"}} {
		var out, errb bytes.Buffer
		if rc := runSwitch(args, &out, &errb); rc != 2 {
			t.Errorf("%s: rc=%d", name, rc)
		}
	}
	var out2, err2 bytes.Buffer
	if rc := runSwitch([]string{"-h"}, &out2, &err2); rc != 0 {
		t.Errorf("-h rc=%d", rc)
	}
	if rc, _, errs := func() (int, string, string) {
		var o, e bytes.Buffer
		rc := runSwitch([]string{"j1", "main", "--socket", filepath.Join(t.TempDir(), "none.sock")}, &o, &e)
		return rc, o.String(), e.String()
	}(); rc != 1 || !strings.Contains(errs, "cannot reach the daemon") {
		t.Errorf("daemon down rc=%d err=%q", rc, errs)
	}
}

const policyYAML = `
pool: {enabled: true}
policy: {strategy: [next-available]}
accounts:
  - {name: a, priority: 1}
  - {name: b, priority: 2, expires_at: 2020-01-01}
  - {name: c, kind: api_key, budget: {day_usd: 5}}
projects:
  - {match: "/work/pinned/*", pin: [b]}
`

func policyRun(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	rc := accountPolicyTest(args, &out, &errb)
	return rc, out.String(), errb.String()
}

func TestPolicyTestViaDaemon(t *testing.T) {
	fa := newCLIAccounts()
	sock := cliDaemon(t, fa)
	rc, out, errs := policyRun(t, "--socket", sock, "--model", "claude-opus-5-5", "--project", "/work/x", "--long")
	if rc != 0 || errs != "" || !strings.Contains(out, "result:  main: main chosen by best") || !strings.Contains(out, "chain:   best") ||
		!strings.Contains(out, "ACCOUNT") || strings.Contains(out, "offline") {
		t.Fatalf("rc=%d out=%q err=%q", rc, out, errs)
	}
	rc, out, _ = policyRun(t, "--socket", sock, "--json")
	var res api.PolicyTestResponse
	if rc != 0 || json.Unmarshal([]byte(out), &res) != nil || res.Picked != "main" || res.Offline {
		t.Fatalf("json rc=%d out=%q", rc, out)
	}
	// a waiting answer
	fa.policy = api.PolicyTestResponse{Wait: true, Until: tNow, Reason: "no eligible account"}
	if rc, out, _ = policyRun(t, "--socket", sock); rc != 0 || !strings.Contains(out, "result:  wait until 2026-12-01T12:00:00Z: no eligible account") {
		t.Fatalf("wait rc=%d out=%q", rc, out)
	}
	fa.policy = api.PolicyTestResponse{Wait: true, Reason: "no accounts configured"}
	if rc, out, _ = policyRun(t, "--socket", sock); rc != 0 || !strings.Contains(out, "result:  wait: no accounts configured") {
		t.Fatalf("wait rc=%d out=%q", rc, out)
	}
}

func TestPolicyTestStaticDaemonIsAnError(t *testing.T) {
	sock := cliDaemon(t, nil)
	rc, _, errs := policyRun(t, "--socket", sock)
	if rc != 1 || !strings.Contains(errs, "static account") {
		t.Fatalf("rc=%d err=%q", rc, errs)
	}
}

func TestPolicyTestOffline(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "accounts.yaml")
	if err := os.WriteFile(file, []byte(policyYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "none.sock")
	rc, out, errs := policyRun(t, "--socket", sock, "--accounts", file)
	if rc != 0 || !strings.Contains(errs, "offline") || !strings.Contains(out, "offline: usage, running sessions and limits are unknown") ||
		!strings.Contains(out, "result:  a: ") {
		t.Fatalf("rc=%d out=%q err=%q", rc, out, errs)
	}
	for _, want := range []string{"expired 2020-01-01", "trigger expiry", "allow_paid"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// a pinned project: only b is allowed, and b is expired: wait
	rc, out, _ = policyRun(t, "--socket", sock, "--accounts", file, "--project", "/work/pinned/x", "--json")
	var res api.PolicyTestResponse
	if rc != 0 || json.Unmarshal([]byte(out), &res) != nil || !res.Wait || !res.Offline || res.Project != "/work/pinned/x" {
		t.Fatalf("pinned rc=%d out=%q", rc, out)
	}
	// the file comes from $SWAPOS_ACCOUNTS_FILE when no flag is given
	t.Setenv("SWAPOS_ACCOUNTS_FILE", file)
	if rc, out, _ = policyRun(t, "--socket", sock); rc != 0 || !strings.Contains(out, "result:  a: ") {
		t.Fatalf("env rc=%d out=%q", rc, out)
	}
	// no file: an error, not a panic
	rc, _, errs = policyRun(t, "--socket", sock, "--accounts", filepath.Join(dir, "absent.yaml"))
	if rc != 1 || !strings.Contains(errs, "accounts config") {
		t.Fatalf("absent rc=%d err=%q", rc, errs)
	}
	if got := accountsFilePath(""); got != file {
		t.Errorf("env accounts path = %q", got)
	}
	t.Setenv("SWAPOS_ACCOUNTS_FILE", "")
	if got := accountsFilePath(""); got != defaultAccountsFile {
		t.Errorf("default accounts path = %q", got)
	}
}

func TestPolicyTestUsageAndDispatch(t *testing.T) {
	if rc, _, _ := policyRun(t, "stray"); rc != 2 {
		t.Errorf("stray arg rc=%d", rc)
	}
	if rc, _, _ := policyRun(t, "--nope"); rc != 2 {
		t.Errorf("bad flag rc=%d", rc)
	}
	if rc, _, _ := policyRun(t, "-h"); rc != 0 {
		t.Errorf("-h rc=%d", rc)
	}
	for args, want := range map[string]bool{
		"--tool Bash":              true,
		"-tool=Bash":               true,
		"--input {} --cwd /x":      true,
		"--cwd=/x":                 true,
		"":                         false,
		"--project /x --long":      false,
		"--model m --json":         false,
		"--socket /s --accounts f": false,
	} {
		if got := policyTestKind(strings.Fields(args)); got != want {
			t.Errorf("policyTestKind(%q) = %v, want %v", args, got, want)
		}
	}
	// the tool-call gate still answers to its own flags, through runPolicy
	rc, out := capture(t, func() int {
		return runPolicy([]string{"test", "--tool", "Bash", "--input", `{"command":"ls"}`, "--cwd", "/tmp"})
	})
	if rc != 0 || !strings.Contains(out, "decision:") {
		t.Errorf("tool gate rc=%d out=%q", rc, out)
	}
	// no tool flags: the account policy (offline, with a missing file: error 1)
	t.Setenv("SWAPOS_SOCKET", filepath.Join(t.TempDir(), "none.sock"))
	t.Setenv("SWAPOS_ACCOUNTS_FILE", filepath.Join(t.TempDir(), "absent.yaml"))
	rc, out = capture(t, func() int { return runPolicy([]string{"test", "--model", "m"}) })
	if rc != 1 || !strings.Contains(out, "accounts config") {
		t.Errorf("account policy via runPolicy rc=%d out=%q", rc, out)
	}
}
