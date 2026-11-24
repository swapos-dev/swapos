package pool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
	"github.com/swapos-dev/swapos/internal/account/creds"
	"github.com/swapos-dev/swapos/internal/job"
)

type noEndpoint struct{}

func (noEndpoint) Refresh(context.Context, string) (creds.TokenResponse, error) {
	panic("the pool never calls the endpoint itself")
}

type auditRec struct{ account, outcome, detail string }

// fakeRefresher is the pool's view of the Materializer's refresh side.
type fakeRefresher struct {
	mu      sync.Mutex
	infos   map[string]creds.TokenInfo
	inspErr error
	out     map[string]creds.Outcome // default OutcomeRefreshed
	errs    map[string]error
	calls   []string
	audits  []auditRec
	// hook runs inside RefreshIfNeeded (while the account is marked refreshing).
	hook        func(account string)
	sent        map[string]string // fingerprint reported as sent; default "fp-<account>-1"
	pending     map[string]bool
	storeBroken bool
	flushes     int
	// EnsureRunDir: calls, accounts whose source has a login, accounts already
	// written, and an error to return.
	ensures     []string
	ensureLogin map[string]bool
	ensured     map[string]bool
	ensureErr   error
}

func newFakeRefresher() *fakeRefresher {
	return &fakeRefresher{infos: map[string]creds.TokenInfo{}, out: map[string]creds.Outcome{}, errs: map[string]error{},
		sent: map[string]string{}, pending: map[string]bool{}}
}

func (f *fakeRefresher) Inspect(_ context.Context, a string) (creds.TokenInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inspErr != nil {
		return creds.TokenInfo{}, f.inspErr
	}
	ti, ok := f.infos[a]
	if !ok {
		ti = creds.TokenInfo{ExpiresAt: t0.Add(time.Hour), HasRefresh: true, RefreshPrint: "fp-" + a + "-1"}
	}
	return ti, nil
}

func (f *fakeRefresher) RefreshIfNeeded(_ context.Context, a string, ep creds.TokenEndpoint, _ time.Time) (creds.RefreshResult, error) {
	if ep == nil {
		panic("no endpoint")
	}
	f.mu.Lock()
	f.calls = append(f.calls, a)
	out, ok := f.out[a]
	err := f.errs[a]
	hook := f.hook
	sent, hasSent := f.sent[a]
	f.mu.Unlock()
	if hook != nil {
		hook(a)
	}
	if !ok {
		out = creds.OutcomeRefreshed
	}
	if !hasSent {
		sent = "fp-" + a + "-1"
	}
	return creds.RefreshResult{Outcome: out, SentFingerprint: sent}, err
}

// FlushPending: a pending account stays pending while storeBroken is set.
func (f *fakeRefresher) FlushPending(_ context.Context, a string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flushes++
	if !f.pending[a] {
		return false, nil
	}
	if f.storeBroken {
		return true, errors.New("store broken")
	}
	delete(f.pending, a)
	return false, nil
}

// EnsureRunDir records the call; it "writes" only when the test set a login
// for the account in ensureLogin (the fake source) and it is not yet written.
func (f *fakeRefresher) EnsureRunDir(_ context.Context, a string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensures = append(f.ensures, a)
	if f.ensureErr != nil {
		return false, f.ensureErr
	}
	if f.ensureLogin[a] && !f.ensured[a] {
		if f.ensured == nil {
			f.ensured = map[string]bool{}
		}
		f.ensured[a] = true
		return true, nil
	}
	return false, nil
}

func (f *fakeRefresher) ensureList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ensures...)
}

func (f *fakeRefresher) audit(a, o, d string) {
	f.mu.Lock()
	f.audits = append(f.audits, auditRec{a, o, d})
	f.mu.Unlock()
}

func (f *fakeRefresher) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeRefresher) auditList() []auditRec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]auditRec(nil), f.audits...)
}

func newRefreshRig(t *testing.T, yml string) *rig {
	t.Helper()
	r := newRig(t, yml)
	r.ref = newFakeRefresher()
	cfg, err := account.ParseConfig([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	r.pool = r.build(cfg)
	return r
}

func (r *rig) pass() { r.pool.RefreshTokens(bg) }

func TestRefreshPassRefreshesIdleAccounts(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.pass()
	if got := strings.Join(r.ref.callList(), ","); got != "a,b" {
		t.Fatalf("calls = %s", got)
	}
	au := r.ref.auditList()
	if len(au) != 2 || au[0].outcome != "refreshed" || au[0].account != "a" {
		t.Errorf("audit = %+v", au)
	}
	if row := r.row("a"); row.TokenExpiresAt.IsZero() || !row.RefreshEnabled || row.Relogin || row.Refreshing {
		t.Errorf("row = %+v", row)
	}
}

func TestRefreshPassNotNeededIsNotAudited(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.ref.out["a"], r.ref.out["b"] = creds.OutcomeNotNeeded, creds.OutcomeNotNeeded
	r.pass()
	r.pass() // not rate limited: nothing reached the endpoint
	if n := len(r.ref.callList()); n != 4 {
		t.Errorf("calls = %d, want 4", n)
	}
	if au := r.ref.auditList(); len(au) != 0 {
		t.Errorf("audit = %+v", au)
	}
}

func TestRefreshPassSkipsRunningJob(t *testing.T) {
	for _, st := range []job.State{job.Running, job.Stalled, job.Overrun} {
		r := newRefreshRig(t, twoAccounts)
		r.setJobs(newJob("j1", "a", st))
		r.pass()
		if got := strings.Join(r.ref.callList(), ","); got != "b" {
			t.Errorf("%s: calls = %s, want b only", st, got)
		}
	}
}

func TestPassMaterializesIdleAccountWhenLoginAppears(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.ref.out["a"], r.ref.out["b"] = creds.OutcomeNotNeeded, creds.OutcomeNotNeeded
	r.pass()
	if got := strings.Join(r.ref.ensureList(), ","); got != "a,b" {
		t.Fatalf("ensure calls = %s, want a,b (idle accounts with a readable source)", got)
	}
	r.ref.mu.Lock()
	r.ref.ensureLogin = map[string]bool{"a": true}
	r.ref.mu.Unlock()
	r.pass()
	if !r.ref.ensured["a"] || r.ref.ensured["b"] {
		t.Errorf("ensured = %v, want only a", r.ref.ensured)
	}
	if strings.Contains(strings.Join(r.ref.callList(), ","), "x") {
		t.Error("unexpected refresh call")
	}
}

func TestPassDoesNotMaterializeWhileJobRuns(t *testing.T) {
	for _, st := range []job.State{job.Running, job.Stalled, job.Overrun} {
		r := newRefreshRig(t, twoAccounts)
		r.ref.ensureLogin = map[string]bool{"a": true, "b": true}
		r.setJobs(newJob("j1", "a", st))
		r.pass()
		if got := strings.Join(r.ref.ensureList(), ","); got != "b" {
			t.Errorf("%s: ensure calls = %s, want b only", st, got)
		}
		if r.ref.ensured["a"] {
			t.Errorf("%s: account a was materialized under a running job", st)
		}
	}
}

func TestPassDoesNotMaterializePickedAccount(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.ref.ensureLogin = map[string]bool{"a": true, "b": true}
	r.pool.mu.Lock()
	r.pool.picking["a"] = 1
	r.pool.mu.Unlock()
	r.pass()
	if got := strings.Join(r.ref.ensureList(), ","); got != "b" {
		t.Errorf("ensure calls = %s, want b only", got)
	}
}

func TestPassMaterializeNeedsReadableSourceAndLogsErrorOnce(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.ref.inspErr = os.ErrNotExist // the source has no login
	r.pass()
	if got := r.ref.ensureList(); len(got) != 0 {
		t.Fatalf("ensure called without a login in the source: %v", got)
	}
	r.ref.inspErr = nil
	r.ref.ensureErr = errors.New("boom")
	r.pass()
	r.pass()
	if n := strings.Count(r.logs.String(), "cannot put the account's login into its config dir"); n != 2 { // a and b, once each
		t.Errorf("warnings = %d, want 2", n)
	}
}

func TestRefreshPassSkipsPickedNotStarted(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	j := newJob("j1", "", job.Queued)
	r.setJobs(j)
	if acct, ok := r.pool.Pick(bg, j); !ok || acct != "a" {
		t.Fatalf("pick = %q %v", acct, ok)
	}
	r.pass()
	if got := strings.Join(r.ref.callList(), ","); got != "b" {
		t.Fatalf("calls = %s, want b only", got)
	}
	// once the job is seen running the pending entry goes, the job itself holds the account
	j.Account, j.State = "a", job.Running
	r.setJobs(j)
	r.pool.Started(bg, j, r.clk.Now())
	r.clk.Advance(MinRefreshSpacing + time.Second)
	r.pass()
	if got := strings.Join(r.ref.callList(), ","); got != "b,b" {
		t.Errorf("calls = %s", got)
	}
	// a pick that never started is forgotten after pendingTTL
	j2 := newJob("j2", "", job.Queued)
	if acct, ok := r.pool.Pick(bg, j2); !ok || acct != "b" && acct != "a" {
		t.Fatal("pick failed")
	}
}

func TestRefreshPassSkipsPickInFlight(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.pool.mu.Lock()
	r.pool.picking["a"] = 1
	r.pool.mu.Unlock()
	r.pass()
	if got := strings.Join(r.ref.callList(), ","); got != "b" {
		t.Errorf("calls = %s", got)
	}
}

func TestRefreshPassSkipsDrainedReloginAndRefreshFalse(t *testing.T) {
	r := newRefreshRig(t, `
pool: {enabled: true}
accounts:
  - {name: a, priority: 1}
  - {name: b, priority: 2}
  - {name: c, priority: 3, refresh: false}
  - {name: d, priority: 4}
  - {name: k, kind: api_key, budget: {day_usd: 5}}
`)
	if err := r.pool.Drain("b"); err != nil {
		t.Fatal(err)
	}
	r.ref.out["d"] = creds.OutcomeReloginRequired
	r.pass()
	if got := strings.Join(r.ref.callList(), ","); got != "a,d" {
		t.Fatalf("calls = %s, want a,d", got)
	}
	r.clk.Advance(MinRefreshSpacing + time.Second)
	r.pass() // d is relogin_required now and is never refreshed again
	if got := strings.Join(r.ref.callList(), ","); got != "a,d,a" {
		t.Errorf("calls = %s, want a,d,a", got)
	}
	// the Table still shows the token expiry of an account that is not refreshed
	if row := r.row("c"); row.RefreshEnabled || row.TokenExpiresAt.IsZero() {
		t.Errorf("row c = %+v", row)
	}
}

func TestRefreshPassRateLimit(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.pass()
	r.clk.Advance(5 * time.Minute)
	r.pass()
	if n := len(r.ref.callList()); n != 2 {
		t.Fatalf("calls = %d after 5 min, want 2", n)
	}
	r.clk.Advance(5*time.Minute + time.Second)
	r.pass()
	if n := len(r.ref.callList()); n != 4 {
		t.Errorf("calls = %d after 10 min, want 4", n)
	}
}

func TestRefreshPassErrorBacksOffAndKeepsAccount(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.ref.out["a"], r.ref.errs["a"] = creds.OutcomeFailed, creds.ErrTokenTransport
	r.pass()
	r.pass()
	if got := strings.Join(r.ref.callList(), ","); got != "a,b" {
		t.Errorf("calls = %s, want one attempt per account", got)
	}
	if au := r.ref.auditList(); au[0].outcome != "error: transport" {
		t.Errorf("audit = %+v", au)
	}
	if row := r.row("a"); row.Relogin || !row.Eligible {
		t.Errorf("a = %+v", row)
	}
}

func TestReloginRequiredLifecycle(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.ref.out["a"] = creds.OutcomeReloginRequired
	r.pass()
	row := r.row("a")
	if !row.Relogin || row.ReloginAt.IsZero() || row.Eligible || !strings.Contains(row.Reason, "relogin required") {
		t.Fatalf("row a = %+v", row)
	}
	// never picked
	for i := 0; i < 3; i++ {
		if acct, ok := r.pool.Pick(bg, newJob("j"+string(rune('1'+i)), "", job.Queued)); !ok || acct != "b" {
			t.Fatalf("pick = %q %v, want b", acct, ok)
		}
	}
	// stored with the time and a fingerprint, no token
	b, err := os.ReadFile(filepath.Join(r.dir, StateFileName))
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); !strings.Contains(s, "relogin_required") || !strings.Contains(s, "fp-a-1") || strings.Contains(s, "rt-") {
		t.Errorf("state file = %s", s)
	}
	// survives a restart
	cfg, _ := account.ParseConfig([]byte(twoAccounts))
	r.pool = r.build(cfg)
	if !r.row("a").Relogin {
		t.Error("relogin_required lost over a restart")
	}
	// never refreshed again while the credentials are the same
	r.ref.out["a"] = creds.OutcomeRefreshed
	r.clk.Advance(time.Hour)
	before := len(r.ref.callList())
	r.pass()
	for _, c := range r.ref.callList()[before:] {
		if c == "a" {
			t.Fatal("a dead account was refreshed")
		}
	}
	if !r.row("a").Relogin {
		t.Fatal("mark cleared without a credential change")
	}
	// a re-login (another refresh token in the source) clears it
	r.ref.mu.Lock()
	r.ref.infos["a"] = creds.TokenInfo{ExpiresAt: t0.Add(time.Hour), HasRefresh: true, RefreshPrint: "fp-a-2"}
	r.ref.mu.Unlock()
	r.pass()
	if row := r.row("a"); row.Relogin || !row.Eligible {
		t.Fatalf("row a after re-login = %+v", row)
	}
	var cleared bool
	for _, a := range r.ref.auditList() {
		cleared = cleared || (a.account == "a" && a.outcome == OutcomeReloginCleared)
	}
	if !cleared {
		t.Errorf("no relogin_cleared audit: %+v", r.ref.auditList())
	}
	if b, _ := os.ReadFile(filepath.Join(r.dir, StateFileName)); strings.Contains(string(b), "relogin") {
		t.Errorf("state file still has the mark: %s", b)
	}
}

func (r *rig) callsTo(name string) int {
	n := 0
	for _, c := range r.ref.callList() {
		if c == name {
			n++
		}
	}
	return n
}

func (r *rig) auditCount(name, outcome string) int {
	n := 0
	for _, a := range r.ref.auditList() {
		if a.account == name && a.outcome == outcome {
			n++
		}
	}
	return n
}

// New tokens that could not be stored: the old refresh token is blocked (in this
// process and, through the state file, after a restart) and never sent again;
// the mark goes away once the pending tokens are stored.
func TestPersistPendingBlocksTheOldTokenUntilStored(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.ref.out["a"] = creds.OutcomePersistPending
	r.ref.mu.Lock()
	r.ref.pending["a"], r.ref.storeBroken = true, true
	r.ref.mu.Unlock()
	r.pass()
	row := r.row("a")
	if !row.Relogin || row.Eligible {
		t.Fatalf("row a = %+v", row)
	}
	if b, _ := os.ReadFile(filepath.Join(r.dir, StateFileName)); !strings.Contains(string(b), "fp-a-1") {
		t.Fatalf("state file lacks the dead fingerprint: %s", b)
	}
	if got := r.auditCount("a", "persist_pending"); got != 1 {
		t.Errorf("persist_pending audited %d times", got)
	}
	r.ref.out["a"] = creds.OutcomeRefreshed // the endpoint would now succeed: it must not be asked
	for i := 0; i < 3; i++ {
		r.clk.Advance(time.Hour)
		r.pass()
	}
	// restart: a new pool over the same state dir
	cfg, _ := account.ParseConfig([]byte(twoAccounts))
	r.pool = r.build(cfg)
	r.clk.Advance(time.Hour)
	r.pass()
	if n := r.callsTo("a"); n != 1 {
		t.Fatalf("endpoint calls for a = %d, want 1", n)
	}
	if !r.row("a").Relogin {
		t.Fatal("mark lost over the restart")
	}
	// the store works again: the pending tokens are stored and the mark clears
	r.ref.mu.Lock()
	r.ref.storeBroken = false
	r.ref.mu.Unlock()
	// the restarted pool has no memory of the pending flag, so the fingerprint
	// rule clears it once the source holds the new token
	r.ref.mu.Lock()
	r.ref.infos["a"] = creds.TokenInfo{ExpiresAt: t0.Add(8 * time.Hour), HasRefresh: true, RefreshPrint: "fp-a-2"}
	r.ref.mu.Unlock()
	r.pass()
	if row := r.row("a"); row.Relogin || !row.Eligible {
		t.Fatalf("row a after the tokens were stored = %+v", row)
	}
}

// Same process: once FlushPending reports the tokens stored, the mark clears
// even though the stored refresh token may be the same one.
func TestPersistPendingClearsWhenFlushed(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.ref.out["a"] = creds.OutcomePersistPending
	r.ref.mu.Lock()
	r.ref.pending["a"], r.ref.storeBroken = true, true
	r.ref.mu.Unlock()
	r.pass()
	r.clk.Advance(time.Minute)
	r.pass()
	if !r.row("a").Relogin {
		t.Fatal("cleared while the store is broken")
	}
	r.ref.mu.Lock()
	r.ref.storeBroken = false
	r.ref.mu.Unlock()
	r.ref.out["a"] = creds.OutcomeNotNeeded
	r.pass()
	if row := r.row("a"); row.Relogin || !row.Eligible {
		t.Fatalf("row a = %+v", row)
	}
	if r.auditCount("a", OutcomeReloginCleared) != 1 {
		t.Errorf("audit = %+v", r.ref.auditList())
	}
	// the precaution is lifted for good: the token is usable again
	r.clk.Advance(time.Hour)
	r.pass()
	if n := r.callsTo("a"); n != 3 { // the pass that cleared it, and this one
		t.Errorf("calls to a = %d, want 3", n)
	}
}

func TestReloginStoresTheFingerprintThatWasSent(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.ref.out["a"] = creds.OutcomeReloginRequired
	r.ref.sent["a"] = "fp-actually-sent"
	r.pass()
	b, _ := os.ReadFile(filepath.Join(r.dir, StateFileName))
	if !strings.Contains(string(b), "fp-actually-sent") || strings.Contains(string(b), "fp-a-1") {
		t.Errorf("state file = %s", b)
	}
}

// If the state file cannot be written, the token is still never sent again in
// this process.
func TestReloginBlocksInMemoryWhenStateCannotBeSaved(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.pool.statePath = filepath.Join(r.dir, "missing-dir", StateFileName)
	r.ref.out["a"] = creds.OutcomeReloginRequired
	r.pass()
	if r.row("a").Relogin {
		t.Fatal("the state write should have failed")
	}
	r.ref.out["a"] = creds.OutcomeRefreshed
	for i := 0; i < 3; i++ {
		r.clk.Advance(time.Hour)
		r.pass()
	}
	if n := r.callsTo("a"); n != 1 {
		t.Fatalf("calls to a = %d, want 1", n)
	}
	// once the state file works the mark is written
	r.pool.statePath = filepath.Join(r.dir, StateFileName)
	r.pass()
	if !r.row("a").Relogin {
		t.Error("the mark was not written once the state file worked")
	}
	if n := r.callsTo("a"); n != 1 {
		t.Errorf("calls to a = %d", n)
	}
}

func TestNoRefreshTokenIsNotedOncePerCredentialChange(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.ref.out["a"], r.ref.out["b"] = creds.OutcomeNoRefreshToken, creds.OutcomeNotNeeded
	r.ref.infos["a"] = creds.TokenInfo{ExpiresAt: t0.Add(time.Hour)} // no refresh token
	for i := 0; i < 4; i++ {
		r.pass()
		r.clk.Advance(MinRefreshSpacing + time.Second)
	}
	if n := r.callsTo("a"); n != 4 {
		t.Fatalf("calls = %d", n)
	}
	if n := r.auditCount("a", "no_refresh_token"); n != 1 {
		t.Fatalf("audited %d times, want 1", n)
	}
	// other credentials (new expiry) are noted again
	r.ref.mu.Lock()
	r.ref.infos["a"] = creds.TokenInfo{ExpiresAt: t0.Add(2 * time.Hour)}
	r.ref.mu.Unlock()
	r.pass()
	if n := r.auditCount("a", "no_refresh_token"); n != 2 {
		t.Errorf("audited %d times, want 2", n)
	}
}

func TestReloginDoneClearsByHand(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.ref.out["a"] = creds.OutcomeReloginRequired
	r.pass()
	if err := r.pool.ReloginDone("a"); err != nil {
		t.Fatal(err)
	}
	if row := r.row("a"); row.Relogin || !row.Eligible {
		t.Fatalf("row = %+v", row)
	}
	if err := r.pool.ReloginDone("a"); err != nil { // idempotent
		t.Fatal(err)
	}
	if err := r.pool.ReloginDone("nope"); err == nil {
		t.Error("unknown account accepted")
	}
	n := 0
	for _, a := range r.ref.auditList() {
		if a.outcome == OutcomeReloginDone {
			n++
		}
	}
	if n != 1 {
		t.Errorf("relogin_done audited %d times", n)
	}
}

func TestRefreshedTriggersOneUsagePoll(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.usage("a", 20, 30)
	r.usage("b", 10, 10)
	r.clk.Advance(time.Minute)
	r.ref.out["b"] = creds.OutcomeNotNeeded
	r.pass()
	r.src.mu.Lock()
	reads := r.src.reads
	r.src.mu.Unlock()
	if reads != 1 {
		t.Fatalf("usage reads = %d, want 1 (account a only)", reads)
	}
	if row := r.row("a"); row.Windows[account.Window5h].UsedPct != 20 {
		t.Errorf("row a = %+v", row)
	}
}

func TestInspectErrorSkipsAccount(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.ref.inspErr = creds.ErrNoCredentials
	r.pass()
	if n := len(r.ref.callList()); n != 0 {
		t.Errorf("calls = %d", n)
	}
}

// While RefreshIfNeeded runs, no pick can choose the account (it would get the
// old token); once it is done the account is back.
func TestPickNeverSeesAccountMidRefresh(t *testing.T) {
	r := newRefreshRig(t, `
pool: {enabled: true}
accounts:
  - {name: a}
`)
	inCall, release := make(chan struct{}), make(chan struct{})
	r.ref.hook = func(string) {
		close(inCall)
		<-release
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.pass()
	}()
	<-inCall

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if acct, ok := r.pool.Pick(bg, newJob("jx"+string(rune('a'+i)), "", job.Queued)); ok {
				t.Errorf("picked %q while its token was being refreshed", acct)
			}
			r.pool.Table(bg)
		}()
	}
	wg.Wait()
	if row := r.row("a"); !row.Refreshing || row.Eligible {
		t.Errorf("row during refresh = %+v", row)
	}
	close(release)
	<-done
	if acct, ok := r.pool.Pick(bg, newJob("jy", "", job.Queued)); !ok || acct != "a" {
		t.Errorf("pick after refresh = %q %v", acct, ok)
	}
}

// Picks and refresh passes racing: a refresh never runs while a pick holds the
// account (decided but no pending entry yet) or has it pending.
func TestRefreshAndPickNeverOverlap(t *testing.T) {
	r := newRefreshRig(t, `
pool: {enabled: true}
accounts:
  - {name: a}
`)
	var refreshes int
	r.ref.hook = func(string) {
		// the refresh was claimed: nobody is mid-pick and nothing is pending
		p := r.pool
		p.mu.Lock()
		if p.picking["a"] != 0 || p.pendingOnLocked("a", p.clk.Now()) || !p.refreshing["a"] {
			t.Errorf("refresh started with picking=%d pending=%v refreshing=%v", p.picking["a"], p.pendingOnLocked("a", p.clk.Now()), p.refreshing["a"])
		}
		refreshes++
		p.mu.Unlock()
		time.Sleep(200 * time.Microsecond)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			// as if the picked jobs had started and the spacing had passed
			r.pool.mu.Lock()
			clear(r.pool.pend)
			clear(r.pool.lastRefresh)
			r.pool.mu.Unlock()
			r.pass()
		}
	}()
	for i := 0; i < 300; i++ {
		r.pool.Pick(bg, newJob("j"+string(rune('a'+i%26)), "", job.Queued))
		r.pool.Table(bg)
	}
	close(stop)
	wg.Wait()
	r.pool.mu.Lock()
	n := refreshes
	r.pool.mu.Unlock()
	if n == 0 {
		t.Error("no refresh ran during the test")
	}
}

func TestRunTokenRefreshStopsAndIsOffWithoutRefresher(t *testing.T) {
	r := newRig(t, twoAccounts) // no refresher
	r.pool.RunTokenRefresh(bg)  // returns at once
	r.pool.RefreshTokens(bg)

	r = newRefreshRig(t, twoAccounts)
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { r.pool.RunTokenRefresh(ctx); close(done) }()
	deadline := time.After(5 * time.Second)
	for len(r.ref.callList()) < 2 {
		select {
		case <-deadline:
			t.Fatal("no first pass")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunTokenRefresh did not stop")
	}
}

// The server rotated the refresh token: once the new tokens are stored the old
// token stays blocked, even if it shows up in the source again (a restored
// backup), because resending a rotated token can revoke the new login.
func TestPersistPendingKeepsRotatedTokenBlocked(t *testing.T) {
	r := newRefreshRig(t, twoAccounts)
	r.ref.out["a"] = creds.OutcomePersistPending
	r.ref.mu.Lock()
	r.ref.pending["a"] = true
	r.ref.mu.Unlock()
	r.pass() // sends fp-a-1, new tokens pending
	r.ref.mu.Lock()
	r.ref.infos["a"] = creds.TokenInfo{ExpiresAt: t0.Add(2 * time.Hour), HasRefresh: true, RefreshPrint: "fp-a-2"}
	r.ref.mu.Unlock()
	r.ref.out["a"] = creds.OutcomeNotNeeded
	r.clk.Advance(time.Minute)
	r.pass() // flushed: relogin cleared, fp-a-2 usable
	if row := r.row("a"); row.Relogin {
		t.Fatalf("row a = %+v", row)
	}
	before := r.callsTo("a")
	r.ref.mu.Lock()
	r.ref.infos["a"] = creds.TokenInfo{ExpiresAt: t0, HasRefresh: true, RefreshPrint: "fp-a-1"}
	r.ref.mu.Unlock()
	r.clk.Advance(time.Hour)
	r.pass()
	if n := r.callsTo("a"); n != before {
		t.Errorf("rotated token was sent again: calls %d -> %d", before, n)
	}
	if !r.row("a").Relogin {
		t.Error("rotated token in the source is not marked relogin_required")
	}
}
