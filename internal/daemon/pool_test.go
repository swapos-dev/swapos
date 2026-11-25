package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
	"github.com/swapos-dev/swapos/internal/account/pool"
	"github.com/swapos-dev/swapos/internal/account/usage"
	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
)

const testToken = "sk-test-not-a-real-token"

// poolFiles makes an accounts.yaml, a credential store with one login per
// account and an empty run dir, all in temp dirs (0700, as the stores demand).
func poolFiles(t *testing.T, work, yml string, accounts ...string) (file, credDir, runDir string) {
	t.Helper()
	file = filepath.Join(work, "accounts.yaml")
	credDir = filepath.Join(work, "creds")
	runDir = filepath.Join(work, "run")
	for _, d := range []string{credDir, runDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	login := `{"claudeAiOauth":{"accessToken":"` + testToken + `","refreshToken":"r","expiresAt":4102444800000,"scopes":["user:profile","user:inference"]}}`
	for _, a := range accounts {
		d := filepath.Join(credDir, a)
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, ".credentials.json"), []byte(login), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return file, credDir, runDir
}

// poolMut points a config at those files; usage polling stays off (no network).
func poolMut(file, credDir, runDir string) func(*Config, string) {
	return func(cfg *Config, _ string) {
		cfg.AccountsFile, cfg.CredentialsDir, cfg.AccountsRunDir = file, credDir, runDir
		cfg.Usage.Endpoint = false
	}
}

const twoAcctYAML = `
pool: {enabled: true}
policy: {strategy: [next-available], cooldown: 1s}
accounts:
  - {name: a, priority: 1}
  - {name: b, priority: 2}
`

// limitClaude is a fake claude: it records the config dir it runs with; on
// account "a" it writes a synthetic rate-limit entry to the session transcript
// and exits 1, on any other account it exits 0.
func limitClaude(t *testing.T, dir string) (bin, log string) {
	t.Helper()
	bin, log = filepath.Join(dir, "claude-limit"), filepath.Join(dir, "runs.txt")
	script := `#!/bin/sh
sid=""
while [ $# -gt 0 ]; do
  case "$1" in --session-id|--resume) sid="$2"; shift;; esac
  shift
done
echo "$CLAUDE_CONFIG_DIR" >> ` + log + `
case "$CLAUDE_CONFIG_DIR" in
  */a/config)
    ts=$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)
    reset=$(( $(date +%s) + 7200 ))
    for d in "$CLAUDE_CONFIG_DIR"/projects/*/; do
      printf '{"type":"assistant","timestamp":"%s","isApiErrorMessage":true,"error":"rate_limit","quotaLimits":{"resetsAt":%s,"rateLimitType":"five_hour"},"message":{"model":"<synthetic>"}}\n' "$ts" "$reset" >> "${d}${sid}.jsonl"
    done
    exit 1;;
  *)
    ts=$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)
    for d in "$CLAUDE_CONFIG_DIR"/projects/*/; do
      printf '{"type":"assistant","timestamp":"%s","message":{"model":"claude-sonnet-5-5","content":[{"type":"text","text":"done"}]}}\n' "$ts" >> "${d}${sid}.jsonl"
    done;;
esac
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func TestPoolModeRunsJobOnPoolAccount(t *testing.T) {
	var file, credDir, runDir string
	r := startWith(t, 0, func(cfg *Config, work string) {
		file, credDir, runDir = poolFiles(t, work, "accounts:\n  - {name: main}\n", "main")
		poolMut(file, credDir, runDir)(cfg, work)
	})
	r.submit(t, "p1")
	v := r.waitState(t, "p1", "done")
	if v.Account != "main" {
		t.Fatalf("job account = %q, want main", v.Account)
	}
	args, err := os.ReadFile(r.argsF)
	if err != nil || !strings.Contains(string(args), "--session-id") {
		t.Fatalf("claude args: %q, %v", args, err)
	}
	// The job held the run copy (Acquire) and gave it back when its process tree
	// was gone: synced to the source and deleted, not left behind.
	if _, err := os.Stat(filepath.Join(runDir, "main", "config")); !os.IsNotExist(err) {
		t.Fatalf("run copy still there after the job ended: %v", err)
	}
	if _, err := os.Stat(filepath.Join(credDir, "main", ".credentials.json")); err != nil {
		t.Fatalf("credential source lost its login: %v", err)
	}
	if !strings.Contains(r.logs.String(), "account pool enabled") {
		t.Errorf("no pool log line\n%s", r.logs)
	}

	ctx := context.Background()
	rows, err := r.client.Accounts(ctx)
	if err != nil || len(rows) != 1 || rows[0].Name != "main" || !rows[0].Eligible {
		t.Fatalf("Accounts = %+v, %v", rows, err)
	}
	// nothing secret in what the API shows
	raw, _ := json.Marshal(rows)
	if strings.Contains(string(raw), testToken) || strings.Contains(string(raw), credDir) {
		t.Fatalf("account table leaks credentials or paths: %s", raw)
	}
	// no usage source is enabled: refresh says so
	if _, err := r.client.RefreshAccount(ctx, "main"); !isStatus(err, 501) {
		t.Fatalf("refresh without a usage source = %v", err)
	}
	// operator state survives in the state dir, owner only
	if _, err := r.client.Drain(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(r.cfg.StateDir, pool.StateFileName))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file: %v %v", fi, err)
	}
	if _, err := r.client.SetExpires(ctx, "main", "2099-01-01"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.client.Drain(ctx, "nope"); !isStatus(err, 404) {
		t.Fatalf("Drain(nope) = %v", err)
	}
	if _, err := r.client.SetExpires(ctx, "main", "someday"); !isStatus(err, 400) {
		t.Fatalf("SetExpires(bad) = %v", err)
	}
	pt, err := r.client.PolicyTest(ctx, api.PolicyQuery{})
	if err != nil || !pt.Wait { // drained: nothing to pick
		t.Fatalf("PolicyTest = %+v, %v", pt, err)
	}
	// a drained pool keeps new jobs queued
	r.submit(t, "p2")
	time.Sleep(300 * time.Millisecond)
	if v, _ := r.client.Get(ctx, "p2"); v.State != "queued" {
		t.Fatalf("job on a drained pool = %+v", v)
	}
	if _, err := r.client.Undrain(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	r.waitState(t, "p2", "done")
}

func isStatus(err error, code int) bool {
	var se *api.StatusError
	return errors.As(err, &se) && se.Status == code
}

func TestLimitOnOneAccountMovesJobToTheOther(t *testing.T) {
	var logPath string
	r := startWith(t, 0, func(cfg *Config, work string) {
		poolMut(poolFiles(t, work, twoAcctYAML, "a", "b"))(cfg, work)
		cfg.ClaudeBinary, logPath = limitClaude(t, work)
	})
	r.submit(t, "lim")
	defer func() {
		if t.Failed() {
			evs, _ := r.client.Events(context.Background(), "lim")
			for _, e := range evs {
				t.Logf("event %s %s %s", e.At.Format("15:04:05.000"), e.Kind, e.Detail)
			}
			runs, _ := os.ReadFile(logPath)
			t.Logf("claude runs:\n%s", runs)
		}
	}()
	v := r.waitState(t, "lim", "done")
	if v.Account != "b" {
		t.Fatalf("job finished on %q, want b\n%s", v.Account, r.logs)
	}
	runs, _ := os.ReadFile(logPath)
	lines := strings.Fields(string(runs))
	if len(lines) < 2 || !strings.HasSuffix(lines[0], "/a/config") || !strings.HasSuffix(lines[len(lines)-1], "/b/config") {
		t.Fatalf("claude runs = %v", lines)
	}

	ctx := context.Background()
	evs, err := r.client.Events(ctx, "lim")
	if err != nil {
		t.Fatal(err)
	}
	var sw []api.EventView
	for _, e := range evs {
		if e.Kind == pool.EventSwitch {
			sw = append(sw, e)
		}
	}
	if len(sw) != 1 || !strings.HasPrefix(sw[0].Detail, "from=a to=b reason=") {
		t.Fatalf("switch events = %+v (all: %+v)", sw, evs)
	}
	rows, err := r.client.Accounts(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("Accounts = %+v, %v", rows, err)
	}
	a := rows[0]
	if a.Name != "a" || a.LimitedUntil.IsZero() || a.Eligible || a.Usage["5h"].UsedPct != 100 {
		t.Fatalf("account a after the limit = %+v", a)
	}
	// the limit came from the job's own transcript: b is untouched
	if b := rows[1]; b.Name != "b" || !b.LimitedUntil.IsZero() || len(b.Usage) != 0 {
		t.Fatalf("account b = %+v", b)
	}
}

func TestPoolConflictsWithStaticAccount(t *testing.T) {
	work := t.TempDir()
	file, credDir, runDir := poolFiles(t, work, twoAcctYAML, "a", "b")
	cfg := Defaults()
	cfg.StateDir = filepath.Join(work, "state")
	cfg.Socket = filepath.Join(work, "s.sock")
	cfg.CgroupRoot = CgroupOff
	cfg.SwaposBinary = "/usr/bin/swapos"
	poolMut(file, credDir, runDir)(&cfg, work)
	cfg.Account = Account{Name: "old", ConfigDir: filepath.Join(work, "old")}
	if err := cfg.resolve(); err != nil {
		t.Fatal(err)
	}
	err := Run(context.Background(), &cfg, slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "accounts_file") || !strings.Contains(err.Error(), "account") {
		t.Fatalf("Run = %v, want an error naming both", err)
	}
	if _, serr := os.Stat(cfg.StateDir); serr == nil {
		t.Error("a config error must not create the state dir")
	}
}

func TestPoolModeSelection(t *testing.T) {
	dir := t.TempDir()
	c := Defaults()
	c.AccountsFile = filepath.Join(dir, "accounts.yaml")
	if on, err := c.PoolMode(); on || err != nil {
		t.Fatalf("missing file: %v, %v", on, err)
	}
	if err := os.WriteFile(c.AccountsFile, []byte("accounts: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if on, err := c.PoolMode(); !on || err != nil {
		t.Fatalf("existing file: %v, %v", on, err)
	}
	c.Account = Account{Name: "x", ConfigDir: "/x"}
	if _, err := c.PoolMode(); err == nil || !strings.Contains(err.Error(), "accounts_file") || !strings.Contains(err.Error(), "account") {
		t.Fatalf("conflict: %v", err)
	}
	c.Account = Account{}
	c.AccountsFile = filepath.Join(c.AccountsFile, "inside") // a file is not a directory
	if _, err := c.PoolMode(); err == nil {
		t.Fatal("unreadable accounts_file path accepted")
	}
	c.AccountsFile = ""
	if on, err := c.PoolMode(); on || err != nil {
		t.Fatalf("empty path: %v, %v", on, err)
	}
}

func TestPoolConfigDefaultsAndValidation(t *testing.T) {
	d := Defaults()
	if d.AccountsFile != "/etc/swapos/accounts.yaml" || d.CredentialsDir != "/var/lib/swapos/accounts" ||
		d.AccountsRunDir != "/run/swapos/accounts" || d.RequireTmpfs || !d.Usage.Endpoint || d.Usage.HeaderProbe ||
		d.Usage.HeaderProbeModel != "claude-haiku-5-5" {
		t.Fatalf("defaults = %+v", d)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	body := "accounts_file: /a.yaml\ncredentials_dir: /c\naccounts_run_dir: /r\nrequire_tmpfs: true\n" +
		"usage: {endpoint: false, header_probe: true, header_probe_model: m}\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p, true)
	if err != nil {
		t.Fatal(err)
	}
	if c.AccountsFile != "/a.yaml" || c.CredentialsDir != "/c" || c.AccountsRunDir != "/r" || !c.RequireTmpfs ||
		c.Usage.Endpoint || !c.Usage.HeaderProbe || c.Usage.HeaderProbeModel != "m" {
		t.Fatalf("loaded = %+v", c)
	}
	for name, y := range map[string]string{
		"relative file":  "accounts_file: a.yaml\n",
		"relative creds": "credentials_dir: c\n",
		"relative run":   "accounts_run_dir: r\n",
		"probe no model": "usage: {header_probe: true, header_probe_model: ' '}\n",
		"unknown usage":  "usage: {poll: 1}\n",
	} {
		if err := os.WriteFile(p, []byte(y), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p, true); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestUsageSources(t *testing.T) {
	cfg := Defaults()
	dir := func(a string) string { return "/x/" + a }
	if s := usageSources(&cfg, dir); len(s) != 1 || s[0].Name() != "endpoint" {
		t.Fatalf("default sources = %v", s)
	}
	cfg.Usage.HeaderProbe = true
	if s := usageSources(&cfg, dir); len(s) != 2 || s[1].Name() != "header" {
		t.Fatalf("with probe = %v", s)
	}
	cfg.Usage.Endpoint, cfg.Usage.HeaderProbe = false, false
	if s := usageSources(&cfg, dir); len(s) != 0 {
		t.Fatalf("none = %v", s)
	}
}

func TestTickLoggerAddsPoolWait(t *testing.T) {
	var buf syncBuf
	until := time.Date(2026, 12, 1, 15, 4, 5, 0, time.UTC)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	w := &tickLogger{log: slog.New(slog.NewJSONHandler(&buf, nil)), now: func() time.Time { return now },
		waiting: func() (time.Time, string, bool) { return until, "all limited", true }}
	w.report(fmt.Errorf("tick: %w", claude.ErrNoAccount))
	w.report(claude.ErrNoAccount) // within noAccountWarnEvery: silent
	if n := strings.Count(buf.String(), "jobs are waiting: no account available"); n != 1 ||
		!strings.Contains(buf.String(), "until 2026-12-01T15:04:05Z") {
		t.Fatalf("log = %s", buf.String())
	}
	// unknown time: the message stays as it was
	var buf2 syncBuf
	w = &tickLogger{log: slog.New(slog.NewJSONHandler(&buf2, nil)), now: func() time.Time { return now },
		waiting: func() (time.Time, string, bool) { return time.Time{}, "none", true }}
	w.report(claude.ErrNoAccount)
	if strings.Contains(buf2.String(), " until ") || !strings.Contains(buf2.String(), "no account available") {
		t.Fatalf("log = %s", buf2.String())
	}
}

func TestReadTailAndLimitEventHelpers(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(p, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := readTail(p, 4); err != nil || string(b) != "6789" {
		t.Fatalf("readTail = %q, %v", b, err)
	}
	if b, err := readTail(p, 100); err != nil || string(b) != "0123456789" {
		t.Fatalf("readTail all = %q, %v", b, err)
	}
	if _, err := readTail(filepath.Dir(p), 4); err == nil {
		t.Fatal("readTail of a directory")
	}
	if _, err := readTail(p+".missing", 4); err == nil {
		t.Fatal("readTail of a missing file")
	}
	// a runtime that never started the job cannot attribute a limit to an account
	rt := claude.NewRuntime(claude.RuntimeConfig{Specs: func(string) (claude.RunSpec, error) { return claude.RunSpec{Dir: "/w"}, nil }, Store: t.TempDir()})
	if _, ok := limitEventOf(rt, &job.Job{ID: "j", Session: "s1", Account: "a"}, time.Now()); ok {
		t.Fatal("limit event without a started process")
	}
}

// stubMat is a pool.Materializer that touches nothing.
type stubMat struct{}

func (stubMat) Prepare(_ context.Context, a string) (string, error) { return "/cfg/" + a, nil }
func (stubMat) Sync(context.Context, string) (bool, error)          { return false, nil }
func (stubMat) ConfigDir(a string) string                           { return "/cfg/" + a }

type scriptedSource struct {
	err   error
	calls int
}

func (s *scriptedSource) Name() string { return "scripted" }
func (s *scriptedSource) Read(_ context.Context, _ string) (account.Usage, error) {
	s.calls++
	if s.err != nil {
		return account.Usage{}, s.err
	}
	return account.Usage{Source: "scripted", Windows: map[string]account.WindowUsage{
		account.Window5h: {UsedPct: 42, ResetsAt: time.Now().Add(2 * time.Hour)},
	}}, nil
}

func newTestPoolAPI(t *testing.T, src usage.Source) poolAPI {
	t.Helper()
	cfg, err := account.ParseConfig([]byte("pool: {enabled: true}\naccounts:\n  - {name: a, priority: 3, tags: [x]}\n  - {name: b}\n"))
	if err != nil {
		t.Fatal(err)
	}
	var poller *usage.Poller
	if src != nil {
		poller = &usage.Poller{Sources: []usage.Source{src}, Clock: clock.Real{}}
	}
	p, err := pool.New(pool.Options{Config: cfg, Materializer: stubMat{}, Poller: poller, StateDir: t.TempDir(),
		Jobs: func(context.Context) ([]*job.Job, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	return poolAPI{p: p, usageSources: src != nil}
}

func TestPoolAPIAdapter(t *testing.T) {
	ctx := context.Background()
	src := &scriptedSource{}
	a := newTestPoolAPI(t, src)

	if err := a.Refresh(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	rows, err := a.Accounts(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("Accounts = %+v, %v", rows, err)
	}
	ra := rows[0]
	if ra.Name != "a" || ra.Priority == nil || *ra.Priority != 3 || ra.Usage["5h"].UsedPct != 42 ||
		ra.UsageSource != "scripted" || len(ra.Tags) != 1 || ra.Poll.LastSuccess.IsZero() {
		t.Fatalf("row a = %+v", ra)
	}
	if rows[1].Priority != nil {
		t.Fatalf("b has no priority: %+v", rows[1])
	}

	// asked again at once: too soon, with a time to wait
	var re *api.RetryError
	if err := a.Refresh(ctx, "a"); !errors.As(err, &re) || re.After <= 0 || !strings.Contains(re.Msg, "too soon") {
		t.Fatalf("second refresh = %v", err)
	}
	if err := a.Refresh(ctx, "zzz"); !errors.Is(err, api.ErrUnknownAccount) {
		t.Fatalf("refresh unknown = %v", err)
	}
	// a 429 from the source blocks the poller: retry-after, no source text
	rl := &scriptedSource{err: &usage.RateLimitedError{RetryAfter: time.Minute}}
	b := newTestPoolAPI(t, rl)
	if err := b.Refresh(ctx, "a"); err == nil || errors.As(err, &re) {
		t.Fatalf("first 429 refresh = %v, want the plain failure", err)
	}
	if err := b.Refresh(ctx, "a"); !errors.As(err, &re) || re.After < 10*time.Minute {
		t.Fatalf("blocked refresh = %v", err)
	}
	// a failing source: the class only
	fs := newTestPoolAPI(t, &scriptedSource{err: fmt.Errorf("%w: secret detail", usage.ErrUnauthorized)})
	if err := fs.Refresh(ctx, "a"); err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("failing refresh = %v", err)
	}
	// no usage source: unavailable
	none := newTestPoolAPI(t, nil)
	if err := none.Refresh(ctx, "a"); !errors.Is(err, api.ErrUnavailable) {
		t.Fatalf("refresh without sources = %v", err)
	}

	if err := a.Drain(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if rows, _ := a.Accounts(ctx); !rows[0].Drained || rows[0].Eligible {
		t.Fatalf("a after drain = %+v", rows[0])
	}
	if err := a.Undrain(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := a.Drain(ctx, "zzz"); !errors.Is(err, api.ErrUnknownAccount) {
		t.Fatalf("drain unknown = %v", err)
	}
	if err := a.SetExpires(ctx, "a", "2099-01-01"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetExpires(ctx, "a", "none"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetExpires(ctx, "a", "someday"); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("bad expires = %v", err)
	}
	if err := a.Prefer(ctx, "j1", "b", "round-robin"); err != nil {
		t.Fatal(err)
	}
	if err := a.Prefer(ctx, "j1", "b", "bogus"); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("bad strategy = %v", err)
	}
	if err := a.Prefer(ctx, "j1", "zzz", ""); !errors.Is(err, api.ErrUnknownAccount) {
		t.Fatalf("prefer unknown = %v", err)
	}
	pt, err := a.PolicyTest(ctx, api.PolicyQuery{Project: "/p", Model: "claude-opus-5-5", Long: true})
	if err != nil || pt.Picked == "" || len(pt.Accounts) != 2 || !pt.Long || pt.Project != "/p" {
		t.Fatalf("PolicyTest = %+v, %v", pt, err)
	}
	if mapErr(nil) != nil || mapErr(errors.New("plain")).Error() != "plain" {
		t.Fatal("mapErr")
	}
}
