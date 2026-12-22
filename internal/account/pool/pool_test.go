package pool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
	"github.com/swapos-dev/swapos/internal/account/usage"
	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// twoAccounts: deterministic (next-available = priority order), pool on.
const twoAccounts = `
pool: {enabled: true}
policy:
  strategy: [next-available]
  concurrency: 3
accounts:
  - {name: a, priority: 1}
  - {name: b, priority: 2}
`

type fakeMat struct {
	mu       sync.Mutex
	prepErr  map[string]error
	prepared []string
	synced   []string
	syncErr  error
}

func (m *fakeMat) Prepare(_ context.Context, a string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepared = append(m.prepared, a)
	if err := m.prepErr[a]; err != nil {
		return "", err
	}
	return "/cfg/" + a, nil
}

func (m *fakeMat) Sync(_ context.Context, a string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.synced = append(m.synced, a)
	return false, m.syncErr
}

func (m *fakeMat) ConfigDir(a string) string { return "/cfg/" + a }

func (m *fakeMat) setPrepErr(a string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.prepErr == nil {
		m.prepErr = map[string]error{}
	}
	m.prepErr[a] = err
}

func (m *fakeMat) preparedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.prepared)
}

// fakeSrc is a usage.Source with readings set by the test.
type fakeSrc struct {
	mu   sync.Mutex
	pct  map[string][2]float64 // account -> 5h, weekly
	errs map[string]error
	clk  *clock.Fake
	// reads counts Read calls.
	reads int
}

func (s *fakeSrc) Name() string { return "fake" }

// setErr changes the error of an account while a background refresh may read it;
// nil removes it.
func (s *fakeSrc) setErr(a string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.errs, a)
		return
	}
	s.errs[a] = err
}

func (s *fakeSrc) Read(_ context.Context, a string) (account.Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	if err := s.errs[a]; err != nil {
		return account.Usage{}, err
	}
	p, ok := s.pct[a]
	if !ok {
		return account.Usage{}, usage.ErrNoToken
	}
	now := s.clk.Now()
	return account.Usage{Source: "fake", Windows: map[string]account.WindowUsage{
		account.Window5h:     {UsedPct: p[0], ResetsAt: now.Add(3 * time.Hour)},
		account.WindowWeekly: {UsedPct: p[1], ResetsAt: now.Add(72 * time.Hour)},
	}}, nil
}

type evRec struct{ job, kind, detail string }

type rig struct {
	t      *testing.T
	clk    *clock.Fake
	mat    *fakeMat
	src    *fakeSrc
	poller *usage.Poller
	pool   *Pool
	dir    string
	logs   logBuf
	ref    *fakeRefresher // set before build to enable token refresh

	mu      sync.Mutex
	jobs    []*job.Job
	jobsErr error
	events  []evRec
}

func newRig(t *testing.T, yml string) *rig {
	t.Helper()
	cfg, err := account.ParseConfig([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, clk: clock.NewFake(t0), mat: &fakeMat{}, dir: t.TempDir()}
	r.src = &fakeSrc{clk: r.clk, pct: map[string][2]float64{}, errs: map[string]error{}}
	r.poller = &usage.Poller{Sources: []usage.Source{r.src}, Clock: r.clk, Jitter: -1}
	r.pool = r.build(cfg)
	return r
}

func (r *rig) build(cfg *account.Config) *Pool {
	r.t.Helper()
	opt := Options{
		Config: cfg, Materializer: r.mat, Poller: r.poller, Clock: r.clk, StateDir: r.dir,
		Logger: slog.New(slog.NewTextHandler(&r.logs, nil)),
		Jobs: func(context.Context) ([]*job.Job, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.jobsErr != nil {
				return nil, r.jobsErr
			}
			out := make([]*job.Job, len(r.jobs))
			for i, j := range r.jobs {
				c := *j
				out[i] = &c
			}
			return out, nil
		},
		Spec: func(string) (string, string, error) { return "/work/proj", "claude-sonnet-5-5", nil },
		Event: func(_ context.Context, id, kind, detail string) {
			r.mu.Lock()
			r.events = append(r.events, evRec{id, kind, detail})
			r.mu.Unlock()
		},
	}
	if r.ref != nil {
		opt.Refresher, opt.TokenEndpoint, opt.Audit = r.ref, noEndpoint{}, r.ref.audit
	}
	p, err := New(opt)
	if err != nil {
		r.t.Fatal(err)
	}
	return p
}

func (r *rig) setJobs(js ...*job.Job) {
	r.mu.Lock()
	r.jobs = js
	r.mu.Unlock()
}

func (r *rig) eventList() []evRec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]evRec(nil), r.events...)
}

// usage sets readings and polls once (the clock moves 4 minutes, past the
// poll interval, so every account is due).
func (r *rig) usage(a string, h5, wk float64) {
	r.src.mu.Lock()
	r.src.pct[a] = [2]float64{h5, wk}
	r.src.mu.Unlock()
}

func (r *rig) poll() {
	r.clk.Advance(4 * time.Minute)
	r.poller.Tick(context.Background())
}

func (r *rig) row(name string) Row {
	r.t.Helper()
	rows, err := r.pool.Table(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	for _, row := range rows {
		if row.Name == name {
			return row
		}
	}
	r.t.Fatalf("no row %s", name)
	return Row{}
}

func newJob(id, acct string, st job.State) *job.Job {
	return &job.Job{ID: id, Account: acct, State: st, Session: "sess-" + id}
}

var bg = context.Background()

func TestPickNewJobUsesPolicyAndPreparesAccount(t *testing.T) {
	r := newRig(t, twoAccounts)
	j := newJob("j1", "", job.Queued)
	got, ok := r.pool.Pick(bg, j)
	if !ok || got != "a" {
		t.Fatalf("Pick = %q, %v; want a", got, ok)
	}
	if len(r.mat.prepared) != 1 || r.mat.prepared[0] != "a" {
		t.Fatalf("prepared = %v", r.mat.prepared)
	}
	if d := r.pool.ConfigDir("a"); d != "/cfg/a" {
		t.Fatalf("ConfigDir = %q", d)
	}
	if _, _, waiting := r.pool.Waiting(); waiting {
		t.Fatal("Waiting after a successful pick")
	}
	// a first start is not a switch
	j.Account = "a"
	r.pool.Started(bg, j, r.clk.Now())
	if ev := r.eventList(); len(ev) != 0 {
		t.Fatalf("first assignment emitted %v", ev)
	}
}

func TestSwitchOnLimit(t *testing.T) {
	r := newRig(t, twoAccounts)
	j := newJob("j1", "a", job.WaitingReset)
	j.ResetAt = t0.Add(2 * time.Hour)
	r.setJobs(j)

	if err := r.pool.Limited("a", claude.LimitEvent{At: t0, ResetsAt: t0.Add(2 * time.Hour), RateLimitType: "five_hour"}); err != nil {
		t.Fatal(err)
	}
	// CanResume probes Pick: the answer is b, and nothing is recorded yet.
	got, ok := r.pool.Pick(bg, j)
	if !ok || got != "b" {
		t.Fatalf("Pick = %q, %v; want b", got, ok)
	}
	r.pool.Started(bg, j, r.clk.Now()) // the job still has account a: the start did not happen
	if ev := r.eventList(); len(ev) != 0 {
		t.Fatalf("event before the job ran on b: %v", ev)
	}
	// the real start picks again, then the job shows up running on b
	if got, _ = r.pool.Pick(bg, j); got != "b" {
		t.Fatalf("second Pick = %q", got)
	}
	j.Account, j.State = "b", job.Running
	r.pool.Started(bg, j, r.clk.Now())
	r.pool.Started(bg, j, r.clk.Now()) // idempotent
	ev := r.eventList()
	if len(ev) != 1 || ev[0].kind != EventSwitch || ev[0].job != "j1" {
		t.Fatalf("events = %v", ev)
	}
	if !strings.HasPrefix(ev[0].detail, "from=a to=b reason=") || !strings.Contains(ev[0].detail, " chain=") ||
		strings.ContainsAny(ev[0].detail, "\n") {
		t.Fatalf("detail = %q", ev[0].detail)
	}
	if r.row("a").LimitedUntil.IsZero() {
		t.Fatal("a is not shown as limited")
	}
	if w := r.row("a").Windows[account.Window5h]; w.UsedPct != 100 {
		t.Fatalf("limit event did not reach the usage: %+v", w)
	}
}

func TestLimitHitBypassesCooldown(t *testing.T) {
	r := newRig(t, twoAccounts)
	j := newJob("j1", "a", job.Running)
	r.setJobs(j)
	// j was just switched onto a (cooldown running)
	r.pool.mu.Lock()
	r.pool.lastSwitch["j1"] = t0
	r.pool.mu.Unlock()
	if got, _ := r.pool.Pick(bg, j); got != "a" {
		t.Fatalf("cooldown: Pick = %q, want a kept", got)
	}
	j.State, j.ResetAt = job.WaitingReset, t0.Add(time.Hour)
	if err := r.pool.Limited("a", claude.LimitEvent{ResetsAt: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.pool.Pick(bg, j); got != "b" {
		t.Fatalf("after limit hit: Pick = %q, want b", got)
	}
}

func TestPoolDisabledNeverSwitchesAndWaits(t *testing.T) {
	r := newRig(t, `
policy: {default: a}
accounts:
  - {name: a, priority: 2}
  - {name: b, priority: 1}
`)
	j := newJob("j1", "", job.Queued)
	if got, ok := r.pool.Pick(bg, j); !ok || got != "a" {
		t.Fatalf("Pick = %q, %v; want the default a", got, ok)
	}
	j.Account = "a"
	until := t0.Add(time.Hour)
	if err := r.pool.Limited("a", claude.LimitEvent{ResetsAt: until}); err != nil {
		t.Fatal(err)
	}
	if got, ok := r.pool.Pick(bg, j); ok || got != "" {
		t.Fatalf("Pick = %q, %v; want to wait", got, ok)
	}
	w, reason, waiting := r.pool.Waiting()
	// the pool has a usage source, so the event alone holds for 10 minutes
	if !waiting || !w.Equal(t0.Add(unconfirmedHold)) || !until.After(w) || reason == "" {
		t.Fatalf("Waiting = %v, %q, %v", w, reason, waiting)
	}
	if r.row("b").Eligible || !strings.Contains(r.row("b").Reason, "pool disabled") {
		t.Fatalf("b row = %+v", r.row("b"))
	}
	// the limit ends: a is picked again
	r.clk.Advance(61 * time.Minute)
	if got, ok := r.pool.Pick(bg, j); !ok || got != "a" {
		t.Fatalf("after the reset Pick = %q, %v", got, ok)
	}
	if _, _, waiting := r.pool.Waiting(); waiting {
		t.Fatal("still waiting")
	}
}

func TestDrainUndrainPersist(t *testing.T) {
	r := newRig(t, twoAccounts)
	if err := r.pool.Drain("a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.pool.Pick(bg, newJob("j1", "", job.Queued)); got != "b" {
		t.Fatalf("drained a: Pick = %q", got)
	}
	if row := r.row("a"); !row.Drained || row.Eligible {
		t.Fatalf("row a = %+v", row)
	}
	fi, err := os.Stat(r.dir + "/" + StateFileName)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file: %v %v", fi, err)
	}
	// a new pool (daemon restart) sees the drain
	cfg, _ := account.ParseConfig([]byte(twoAccounts))
	p2 := r.build(cfg)
	if got, _ := p2.Pick(bg, newJob("j2", "", job.Queued)); got != "b" {
		t.Fatalf("after restart Pick = %q", got)
	}
	if err := p2.Undrain("a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := p2.Pick(bg, newJob("j3", "", job.Queued)); got != "a" {
		t.Fatalf("undrained Pick = %q", got)
	}
	if b, _ := os.ReadFile(r.dir + "/" + StateFileName); strings.Contains(string(b), `"a"`) {
		t.Fatalf("empty override kept in the file: %s", b)
	}
	if err := r.pool.Drain("nope"); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("Drain(nope) = %v", err)
	}
	if err := r.pool.Undrain("nope"); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("Undrain(nope) = %v", err)
	}
}

func TestStateWriteFailureRollsBack(t *testing.T) {
	r := newRig(t, twoAccounts)
	if err := os.RemoveAll(r.dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.dir, nil, 0o600); err != nil { // a file where the dir was
		t.Fatal(err)
	}
	if err := r.pool.Drain("a"); err == nil {
		t.Fatal("Drain succeeded without a writable state dir")
	}
	if r.row("a").Drained {
		t.Fatal("a failed Drain changed the state")
	}
}

func TestPreferAndConsume(t *testing.T) {
	r := newRig(t, twoAccounts)
	j := newJob("j1", "a", job.Paused)
	r.setJobs(j)
	if err := r.pool.Prefer("j1", "b", ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // probe and start both honour it
		if got, _ := r.pool.Pick(bg, j); got != "b" {
			t.Fatalf("Pick %d = %q, want b", i, got)
		}
	}
	j.Account, j.State = "b", job.Running
	r.pool.Started(bg, j, r.clk.Now())
	if ev := r.eventList(); len(ev) != 1 || !strings.HasPrefix(ev[0].detail, "from=a to=b reason=manual") {
		t.Fatalf("events = %v", ev)
	}
	// consumed: the next pick is the policy again (a, first by priority)
	j.State = job.WaitingReset
	r.clk.Advance(5 * time.Minute) // past the cooldown
	if got, _ := r.pool.Pick(bg, j); got != "a" {
		t.Fatalf("after use Pick = %q, want a", got)
	}
}

func TestPreferBypassesCooldownAndFallsBack(t *testing.T) {
	r := newRig(t, twoAccounts)
	j := newJob("j1", "b", job.Paused)
	r.setJobs(j)
	r.pool.mu.Lock()
	r.pool.lastSwitch["j1"] = t0 // cooldown: b would be kept
	r.pool.mu.Unlock()
	if err := r.pool.Prefer("j1", "a", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.pool.Pick(bg, j); got != "a" {
		t.Fatalf("manual Pick = %q, want a", got)
	}
	// an ineligible preferred account falls back to the policy and stays
	if err := r.pool.Drain("a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.pool.Pick(bg, j); got != "b" {
		t.Fatalf("fallback Pick = %q, want b", got)
	}
	if err := r.pool.Undrain("a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.pool.Pick(bg, j); got != "a" {
		t.Fatalf("the kept preference was lost: %q", got)
	}
}

func TestPreferStrategyAndErrors(t *testing.T) {
	r := newRig(t, `
pool: {enabled: true}
policy: {strategy: [next-available]}
accounts:
  - {name: a, priority: 1}
  - {name: b, priority: 2}
  - {name: c, priority: 3}
`)
	r.usage("a", 50, 50)
	r.usage("b", 10, 10)
	r.usage("c", 30, 30)
	r.poll()
	j := newJob("j1", "", job.Queued)
	if got, _ := r.pool.Pick(bg, j); got != "a" {
		t.Fatalf("policy Pick = %q", got)
	}
	if err := r.pool.Prefer("j1", "", "best"); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.pool.Pick(bg, j); got != "b" {
		t.Fatalf("strategy best Pick = %q, want b", got)
	}
	if err := r.pool.Prefer("j1", "", "reset-soonest:weekly,best"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"nonsense", "best,,round-robin", "reset-soonest:month"} {
		if err := r.pool.Prefer("j1", "", bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Prefer strategy %q = %v", bad, err)
		}
	}
	if err := r.pool.Prefer("j1", "zzz", ""); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("Prefer unknown = %v", err)
	}
	if err := r.pool.Prefer("", "a", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Prefer without job = %v", err)
	}
	if err := r.pool.Prefer("j1", "", ""); err != nil { // clear
		t.Fatal(err)
	}
	if got, _ := r.pool.Pick(bg, j); got != "a" {
		t.Fatalf("after clear Pick = %q", got)
	}
}

func TestHysteresisAfterSwitch(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.usage("a", 92, 10) // over the 90 % threshold
	r.usage("b", 10, 10)
	r.poll()
	j := newJob("j1", "a", job.Running)
	r.setJobs(j)
	got, ok := r.pool.Pick(bg, j)
	if !ok || got != "b" {
		t.Fatalf("Pick = %q, %v; want b", got, ok)
	}
	j.Account = "b"
	r.pool.Started(bg, j, r.clk.Now())

	r.usage("a", 87, 10) // below the threshold, above threshold - hysteresis (85)
	r.poll()
	if row := r.row("a"); row.Eligible || !strings.Contains(row.Reason, "hysteresis") {
		t.Fatalf("a after the drop to 87: %+v", row)
	}
	r.usage("a", 80, 10)
	r.poll()
	if row := r.row("a"); !row.Eligible {
		t.Fatalf("a after the drop to 80: %+v", row)
	}
}

func TestPrepareFailureFallsBackAndRecovers(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.mat.setPrepErr("a", errors.New("boom"))
	j := newJob("j1", "", job.Queued)
	if got, ok := r.pool.Pick(bg, j); !ok || got != "b" {
		t.Fatalf("Pick = %q, %v; want b", got, ok)
	}
	row := r.row("a")
	if !row.Unavailable || row.Eligible || !strings.Contains(row.Reason, "credentials unavailable") {
		t.Fatalf("row a = %+v", row)
	}
	if n := r.mat.preparedCount(); n != 2 {
		t.Fatalf("Prepare calls = %d, want 2 (a failed, b)", n)
	}
	r.clk.Advance(DefaultUnhealthyFor + time.Second)
	n := r.mat.preparedCount()
	if got, _ := r.pool.Pick(bg, j); got != "b" { // a is tried again after the pause, fails again
		t.Fatalf("Pick after the pause = %q", got)
	}
	if got := r.mat.preparedCount() - n; got != 2 {
		t.Fatalf("Prepare calls after the pause = %d, want 2", got)
	}
	r.mat.setPrepErr("a", nil)
	r.clk.Advance(DefaultUnhealthyFor + time.Second)
	if got, _ := r.pool.Pick(bg, j); got != "a" {
		t.Fatalf("Pick after recovery = %q", got)
	}
	// everything broken: three tries at most, then wait
	r.mat.setPrepErr("a", errors.New("boom"))
	r.mat.setPrepErr("b", errors.New("boom"))
	r.clk.Advance(DefaultUnhealthyFor + time.Second)
	before := r.mat.preparedCount()
	if got, ok := r.pool.Pick(bg, j); ok || got != "" {
		t.Fatalf("Pick with no usable account = %q, %v", got, ok)
	}
	if n := r.mat.preparedCount() - before; n > maxPickTries {
		t.Fatalf("Prepare calls = %d, want at most %d", n, maxPickTries)
	}
	if _, reason, waiting := r.pool.Waiting(); !waiting || reason == "" {
		t.Fatal("not waiting")
	}
}

func TestPrepareCancelledStopsRetrying(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.mat.setPrepErr("a", context.Canceled)
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if _, ok := r.pool.Pick(ctx, newJob("j1", "", job.Queued)); ok {
		t.Fatal("Pick succeeded on a cancelled context")
	}
	if n := r.mat.preparedCount(); n != 1 {
		t.Fatalf("Prepare calls = %d", n)
	}
}

func TestExitedSyncs(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.pool.Exited(bg, newJob("j1", "b", job.Running), t0)
	r.pool.Exited(bg, newJob("j2", "", job.Running), t0) // no account: nothing to sync
	r.mat.syncErr = errors.New("identity mismatch")
	r.pool.Exited(bg, newJob("j3", "a", job.Running), t0) // error is logged, not returned
	if got := strings.Join(r.mat.synced, ","); got != "b,a" {
		t.Fatalf("synced = %q", got)
	}
	// the same exit seen on later ticks syncs once; a new run syncs again
	for i := 0; i < 5; i++ {
		r.pool.Exited(bg, newJob("j1", "b", job.Running), t0)
	}
	if got := strings.Join(r.mat.synced, ","); got != "b,a" {
		t.Fatalf("repeated exit synced again: %q", got)
	}
	r.pool.Exited(bg, newJob("j1", "b", job.Running), t0.Add(time.Minute))
	if got := strings.Join(r.mat.synced, ","); got != "b,a,b" {
		t.Fatalf("next run did not sync: %q", got)
	}
}

func TestConcurrencyCountsRunningJobs(t *testing.T) {
	r := newRig(t, `
pool: {enabled: true}
policy: {strategy: [next-available], concurrency: 1}
accounts:
  - {name: a, priority: 1}
  - {name: b, priority: 2}
`)
	other := newJob("x", "a", job.Running)
	done := newJob("y", "b", job.Done) // finished jobs do not count
	r.setJobs(other, done)
	j := newJob("j1", "", job.Queued)
	if got, _ := r.pool.Pick(bg, j); got != "b" {
		t.Fatalf("a is full: Pick = %q", got)
	}
	// a waiting job on a, whose slot is taken by another job: not counted twice
	r.clk.Advance(pendingTTL) // the pick of j1 above never started: its slot is released
	w := newJob("w", "a", job.WaitingReset)
	r.setJobs(other, w)
	if got, _ := r.pool.Pick(bg, w); got != "b" {
		t.Fatalf("waiting job: Pick = %q, want b", got)
	}
	// a restarting job that holds the slot itself keeps it
	r.setJobs(newJob("w", "a", job.Running))
	if got, _ := r.pool.Pick(bg, w); got != "a" {
		t.Fatalf("restart on own slot: Pick = %q, want a", got)
	}
	if row := r.row("a"); row.Running != 1 {
		t.Fatalf("running = %d", row.Running)
	}
}

func TestSetExpires(t *testing.T) {
	r := newRig(t, `
pool: {enabled: true}
policy: {strategy: [next-available], timezone: Europe/Copenhagen}
accounts:
  - {name: a, priority: 1, expires_at: 2027-06-01}
  - {name: b, priority: 2}
`)
	j := newJob("j1", "", job.Queued)
	if got, _ := r.pool.Pick(bg, j); got != "a" {
		t.Fatalf("Pick = %q", got)
	}
	d, err := r.pool.ParseExpires("2026-12-01") // 00:00 Copenhagen = 23:00 UTC the day before
	if err != nil || !d.Equal(time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)) {
		t.Fatalf("ParseExpires = %v, %v", d, err)
	}
	if err := r.pool.SetExpires("a", d); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.pool.Pick(bg, j); got != "b" {
		t.Fatalf("expired a: Pick = %q", got)
	}
	if row := r.row("a"); !row.ExpiresAt.Equal(d) {
		t.Fatalf("expires = %v", row.ExpiresAt)
	}
	// persisted across a restart
	cfg, _ := account.ParseConfig([]byte(`
pool: {enabled: true}
policy: {strategy: [next-available], timezone: Europe/Copenhagen}
accounts:
  - {name: a, priority: 1, expires_at: 2027-06-01}
  - {name: b, priority: 2}
`))
	p2 := r.build(cfg)
	if got, _ := p2.Pick(bg, j); got != "b" {
		t.Fatalf("after restart Pick = %q", got)
	}
	// clearing falls back to the yaml value
	if err := p2.SetExpires("a", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := p2.Pick(bg, j); got != "a" {
		t.Fatalf("cleared Pick = %q", got)
	}
	if err := p2.SetExpires("zz", d); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("SetExpires(zz) = %v", err)
	}
}

func TestParseExpires(t *testing.T) {
	r := newRig(t, twoAccounts)
	for _, s := range []string{"", "none", "NONE", " "} {
		if d, err := r.pool.ParseExpires(s); err != nil || !d.IsZero() {
			t.Errorf("ParseExpires(%q) = %v, %v", s, d, err)
		}
	}
	if d, err := r.pool.ParseExpires("2026-12-18T10:00:00+01:00"); err != nil || !d.Equal(time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("rfc3339 = %v, %v", d, err)
	}
	if d, err := r.pool.ParseExpires("2026-12-18"); err != nil || !d.Equal(time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("date = %v, %v", d, err)
	}
	for _, bad := range []string{"tomorrow", "2026-13-01", "18/12/2026"} {
		if _, err := r.pool.ParseExpires(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("ParseExpires(%q) = %v", bad, err)
		}
	}
}

func TestLimitedEdgeCases(t *testing.T) {
	r := newRig(t, twoAccounts)
	if err := r.pool.Limited("zz", claude.LimitEvent{ResetsAt: t0.Add(time.Hour)}); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("Limited(zz) = %v", err)
	}
	if err := r.pool.Limited("a", claude.LimitEvent{ResetsAt: t0.Add(-time.Hour)}); err != nil { // already over
		t.Fatal(err)
	}
	if !r.row("a").LimitedUntil.IsZero() {
		t.Fatal("a past event limited the account")
	}
	// with a usage source an event alone holds for 10 minutes, whatever it claims
	if err := r.pool.Limited("a", claude.LimitEvent{ResetsAt: t0.Add(400 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := r.row("a").LimitedUntil; !got.Equal(t0.Add(unconfirmedHold)) {
		t.Fatalf("LimitedUntil = %v, want 10 minutes", got)
	}
}

func TestLimitedWithoutPoller(t *testing.T) {
	cfg, _ := account.ParseConfig([]byte(twoAccounts))
	p, err := New(Options{Config: cfg, Materializer: &fakeMat{}, StateDir: t.TempDir(), Clock: clock.NewFake(t0),
		Jobs: func(context.Context) ([]*job.Job, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Limited("a", claude.LimitEvent{ResetsAt: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.Pick(bg, newJob("j", "", job.Queued)); got != "b" {
		t.Fatalf("Pick = %q", got)
	}
	if err := p.Refresh(bg, "a"); !errors.Is(err, ErrNoUsage) {
		t.Fatalf("Refresh = %v", err)
	}
	if err := p.Refresh(bg, "zz"); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("Refresh(zz) = %v", err)
	}
	rows, err := p.Table(bg)
	if err != nil || len(rows) != 2 || len(rows[0].Windows) != 0 {
		t.Fatalf("Table = %+v, %v", rows, err)
	}
	p.Started(bg, newJob("j", "a", job.Running), t0) // no pending decision: no-op
	p.leaveLocked("a", t0)                           // no poller: nothing to remember
}

func TestRefresh(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.usage("a", 20, 30)
	r.clk.Advance(time.Minute)
	if err := r.pool.Refresh(bg, "a"); err != nil {
		t.Fatal(err)
	}
	row := r.row("a")
	if row.Windows[account.Window5h].UsedPct != 20 || row.UsageSource != "fake" || row.FetchedAt.IsZero() {
		t.Fatalf("row after refresh = %+v", row)
	}
	var tooSoon *usage.TooSoonError
	if err := r.pool.Refresh(bg, "a"); !errors.As(err, &tooSoon) {
		t.Fatalf("immediate refresh = %v, want TooSoonError", err)
	}
}

func TestTableOrderAndPoll(t *testing.T) {
	r := newRig(t, `
pool: {enabled: true}
policy: {strategy: [next-available]}
accounts:
  - {name: z, priority: 1, tags: [work], expires_at: 2027-01-01}
  - {name: m, priority: 2}
  - {name: n}
`)
	r.usage("z", 40, 50)
	r.src.errs["m"] = usage.ErrUnauthorized
	r.poll()
	rows, err := r.pool.Table(bg)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, row := range rows {
		names = append(names, row.Name)
	}
	if strings.Join(names, ",") != "z,m,n" {
		t.Fatalf("order = %v", names)
	}
	z, m, n := rows[0], rows[1], rows[2]
	if !z.HasPriority || z.Priority != 1 || z.Kind != account.KindSubscription || len(z.Tags) != 1 || z.ExpiresAt.IsZero() {
		t.Fatalf("z = %+v", z)
	}
	if z.Windows[account.WindowWeekly].UsedPct != 50 || z.Poll.LastSuccess.IsZero() || !z.Eligible {
		t.Fatalf("z usage/poll = %+v", z)
	}
	if m.Poll.LastError != "unauthorized" || len(m.Windows) != 0 || n.HasPriority {
		t.Fatalf("m = %+v, n = %+v", m, n)
	}
}

func TestDry(t *testing.T) {
	r := newRig(t, `
pool: {enabled: true}
policy: {strategy: [next-available]}
accounts:
  - {name: a, priority: 1}
  - {name: b, priority: 2}
projects:
  - {match: "/work/pinned/*", pin: [b]}
`)
	d, lines, err := r.pool.Dry(bg, "", "", false)
	if err != nil || d.Account != "a" || len(lines) != 2 {
		t.Fatalf("Dry = %+v, %+v, %v", d, lines, err)
	}
	d, lines, _ = r.pool.Dry(bg, "/work/pinned/x", "claude-opus-5-5", true)
	if d.Account != "b" || lines[0].Eligible {
		t.Fatalf("pinned Dry = %+v, %+v", d, lines)
	}
}

func TestJobsErrorFailsClosed(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.jobsErr = errors.New("db gone")
	if got, ok := r.pool.Pick(bg, newJob("j", "", job.Queued)); ok {
		t.Fatalf("Pick = %q with no job list", got)
	}
	if _, err := r.pool.Table(bg); err == nil {
		t.Fatal("Table without jobs")
	}
	if _, _, err := r.pool.Dry(bg, "", "", false); err == nil {
		t.Fatal("Dry without jobs")
	}
	if n := r.mat.preparedCount(); n != 0 {
		t.Fatalf("Prepare ran %d times", n)
	}
}

func TestPendingExpires(t *testing.T) {
	r := newRig(t, twoAccounts)
	j := newJob("j1", "a", job.WaitingReset)
	if err := r.pool.Limited("a", claude.LimitEvent{ResetsAt: t0.Add(30 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.pool.Pick(bg, j); got != "b" {
		t.Fatalf("Pick = %q", got)
	}
	r.clk.Advance(pendingTTL + time.Minute)
	r.pool.Started(bg, j, r.clk.Now()) // the start never happened; the stale pick is dropped
	j.Account = "b"
	r.pool.Started(bg, j, r.clk.Now())
	if ev := r.eventList(); len(ev) != 0 {
		t.Fatalf("stale pending produced %v", ev)
	}
	r.pool.mu.Lock()
	n := len(r.pool.pend)
	r.pool.mu.Unlock()
	if n != 0 {
		t.Fatalf("pending = %d", n)
	}
}

func TestPruneDropsOldPreferences(t *testing.T) {
	r := newRig(t, twoAccounts)
	if err := r.pool.Prefer("j1", "b", ""); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(preferTTL + time.Minute)
	j := newJob("j1", "", job.Queued)
	if got, _ := r.pool.Pick(bg, j); got != "a" {
		t.Fatalf("Pick = %q, the old preference should be gone", got)
	}
}

func TestNewValidates(t *testing.T) {
	cfg, _ := account.ParseConfig([]byte(twoAccounts))
	jobs := func(context.Context) ([]*job.Job, error) { return nil, nil }
	ok := Options{Config: cfg, Materializer: &fakeMat{}, Jobs: jobs, StateDir: t.TempDir()}
	for name, mut := range map[string]func(*Options){
		"config":       func(o *Options) { o.Config = nil },
		"materializer": func(o *Options) { o.Materializer = nil },
		"jobs":         func(o *Options) { o.Jobs = nil },
		"state dir":    func(o *Options) { o.StateDir = "" },
	} {
		o := ok
		mut(&o)
		if _, err := New(o); err == nil {
			t.Errorf("New without %s succeeded", name)
		}
	}
	if _, err := New(ok); err != nil {
		t.Fatal(err)
	}
	// defaults: real clock, discard logger
	p, _ := New(ok)
	if _, ok := p.Pick(bg, newJob("j", "", job.Queued)); !ok {
		t.Fatal("Pick with default clock and no Spec failed")
	}
}

func TestStateForUnknownAccountIsIgnored(t *testing.T) {
	r := newRig(t, twoAccounts)
	if err := os.WriteFile(r.dir+"/"+StateFileName,
		[]byte(`{"version":1,"accounts":{"gone":{"drained":true},"b":{"drained":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _ := account.ParseConfig([]byte(twoAccounts))
	p := r.build(cfg)
	if got, _ := p.Pick(bg, newJob("j", "", job.Queued)); got != "a" {
		t.Fatalf("Pick = %q", got)
	}
	rows, err := p.Table(bg)
	if err != nil || len(rows) != 2 || !rows[1].Drained || rows[0].Drained {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
}

func TestNewRejectsBadState(t *testing.T) {
	cfg, _ := account.ParseConfig([]byte(twoAccounts))
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/"+StateFileName, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := New(Options{Config: cfg, Materializer: &fakeMat{}, StateDir: dir,
		Jobs: func(context.Context) ([]*job.Job, error) { return nil, nil }})
	if err == nil {
		t.Fatal("corrupt state file accepted")
	}
}

func TestConcurrentUse(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.usage("a", 10, 10)
	r.usage("b", 20, 20)
	r.poll()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			j := newJob(fmt.Sprintf("j%d", i), "a", job.WaitingReset)
			for n := 0; n < 40; n++ {
				switch n % 8 {
				case 0:
					r.pool.Pick(bg, j)
				case 1:
					_, _ = r.pool.Table(bg)
				case 2:
					_ = r.pool.Drain("a")
				case 3:
					_ = r.pool.Undrain("a")
				case 4:
					_ = r.pool.Limited("b", claude.LimitEvent{ResetsAt: t0.Add(time.Hour)})
				case 5:
					j.Account = "b"
					r.pool.Started(bg, j, r.clk.Now())
					j.Account = "a"
				case 6:
					_ = r.pool.Prefer(j.ID, "b", "")
				case 7:
					_, _, _ = r.pool.Dry(bg, "", "", false)
					r.pool.Waiting()
					r.pool.Exited(bg, j, t0)
				}
			}
		}()
	}
	wg.Wait()
}

// Only a usage reading taken after a limit event contradicts it: a pool that
// merely forgot the hold has no view.
func TestLimitContradictedNeedsAReading(t *testing.T) {
	r := newRig(t, twoAccounts)
	// The refresh a limit event starts would run at an arbitrary point of the
	// clock steps below and change what the later polls may do.
	r.noRefresh()
	r.usage("a", 20, 30)
	r.poll()
	r.clk.Advance(time.Minute)
	if err := r.pool.Limited("a", claude.LimitEvent{At: r.clk.Now(), ResetsAt: r.clk.Now().Add(48 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if r.pool.LimitContradicted("a") {
		t.Fatal("contradicted while the account is held")
	}
	r.src.setErr("a", usage.ErrUnauthorized)
	r.clk.Advance(time.Hour)
	r.poll()
	if r.pool.LimitContradicted("a") {
		t.Fatal("contradicted by a reading from before the event")
	}
	r.src.setErr("a", nil)
	r.clk.Advance(2 * time.Hour)
	r.poll()
	if !r.pool.LimitContradicted("a") {
		t.Fatal("a low reading after the event contradicts it")
	}
}

func TestLimitContradictedWithoutASource(t *testing.T) {
	cfg, _ := account.ParseConfig([]byte(twoAccounts))
	p, err := New(Options{Config: cfg, Materializer: &fakeMat{}, StateDir: t.TempDir(), Clock: clock.NewFake(t0),
		Jobs: func(context.Context) ([]*job.Job, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if p.LimitContradicted("a") {
		t.Fatal("a pool without a usage source has no view")
	}
}
