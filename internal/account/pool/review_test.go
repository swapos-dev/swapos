package pool

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
	"github.com/swapos-dev/swapos/internal/account/usage"
	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/job"
)

// logBuf is a concurrency-safe log sink.
type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// runNow makes the refresh after a limit event run in the test, one second
// later on the fake clock (a reading must be newer than the event).
func (r *rig) runNow() {
	r.pool.spawn = func(f func()) {
		r.clk.Advance(time.Second)
		f()
	}
}

func (r *rig) noRefresh() { r.pool.spawn = func(func()) {} }

func newRigNoSource(t *testing.T) *rig {
	t.Helper()
	cfg, err := account.ParseConfig([]byte(twoAccounts))
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t, twoAccounts)
	r.poller = &usage.Poller{Clock: r.clk, Jitter: -1} // no source
	r.pool = r.build(cfg)
	return r
}

func fiveHour(after time.Duration) claude.LimitEvent {
	return claude.LimitEvent{ResetsAt: t0.Add(after), RateLimitType: "five_hour"}
}

func TestEventAloneHoldsTenMinutesAndAsksForAReading(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.pool.spawn = func(f func()) { f() }
	if err := r.pool.Limited("a", fiveHour(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r.src.reads != 1 {
		t.Fatalf("source reads = %d, want the refresh the event triggers", r.src.reads)
	}
	if got := r.row("a").LimitedUntil; !got.Equal(t0.Add(unconfirmedHold)) {
		t.Fatalf("LimitedUntil = %v, want 10 minutes", got)
	}
	// the poller's copy is short too: a forged event cannot park the usage window
	u, _ := r.poller.Get("a")
	if w := u.Windows[account.Window5h]; w.UsedPct != 100 || !w.ResetsAt.Equal(t0.Add(unconfirmedHold)) {
		t.Fatalf("poller window = %+v", w)
	}
	if got, _ := r.pool.Pick(bg, newJob("j", "", job.Queued)); got != "b" {
		t.Fatalf("Pick during the hold = %q", got)
	}
	r.clk.Advance(unconfirmedHold + time.Second)
	if got, _ := r.pool.Pick(bg, newJob("j", "", job.Queued)); got != "a" {
		t.Fatalf("Pick after the hold = %q: a forged event must not park the account", got)
	}
}

func TestEventCorroboratedByAReadingHoldsUntilReset(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.runNow()
	r.usage("a", 100, 50)
	ev := fiveHour(2 * time.Hour)
	if err := r.pool.Limited("a", ev); err != nil {
		t.Fatal(err)
	}
	if got := r.row("a").LimitedUntil; !got.Equal(ev.ResetsAt) {
		t.Fatalf("LimitedUntil = %v, want the event's reset", got)
	}
	r.clk.Advance(30 * time.Minute)
	if row := r.row("a"); row.Eligible || !row.LimitedUntil.Equal(ev.ResetsAt) {
		t.Fatalf("a after 30 min = %+v", row)
	}
	// a later reading below 99 % ends the hold and the poller's copy
	r.usage("a", 40, 40)
	r.poll()
	row := r.row("a")
	if !row.LimitedUntil.IsZero() || !row.Eligible || row.Windows[account.Window5h].UsedPct != 40 {
		t.Fatalf("a after a low reading = %+v", row)
	}
}

func TestEventContradictedByAReadingIsDropped(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.runNow()
	r.usage("a", 30, 30)
	if err := r.pool.Limited("a", fiveHour(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	row := r.row("a")
	if !row.LimitedUntil.IsZero() || !row.Eligible || row.Windows[account.Window5h].UsedPct != 30 {
		t.Fatalf("row after a contradicting reading = %+v", row)
	}
	if !strings.Contains(r.logs.String(), "below the limit") {
		t.Errorf("no log line\n%s", r.logs.String())
	}
}

func TestReadingOlderThanTheEventDoesNotCorroborate(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.noRefresh()
	r.usage("a", 100, 50)
	r.poll() // a reading of 100 %, taken before the event
	if err := r.pool.Limited("a", fiveHour(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := r.row("a").LimitedUntil; !got.Equal(r.clk.Now().Add(unconfirmedHold)) {
		t.Fatalf("LimitedUntil = %v", got)
	}
}

// With no usage source nothing confirms an event, so other jobs see the account
// limited for the unconfirmed hold only, never to the (possibly forged) reset.
func TestNoUsageSourceHoldsOnlyTenMinutes(t *testing.T) {
	r := newRigNoSource(t)
	if err := r.pool.Limited("a", claude.LimitEvent{ResetsAt: t0.Add(400 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := r.row("a").LimitedUntil; !got.Equal(t0.Add(unconfirmedHold)) {
		t.Fatalf("LimitedUntil = %v, want 10 minutes", got)
	}
	if !strings.Contains(r.logs.String(), "no usage source") {
		t.Errorf("not logged\n%s", r.logs.String())
	}
	if u, _ := r.poller.Get("a"); u.Windows[account.Window5h].UsedPct != 100 {
		t.Fatalf("usage = %+v", u)
	}
	r.clk.Advance(unconfirmedHold + time.Second)
	if row := r.row("a"); !row.Eligible || !row.LimitedUntil.IsZero() {
		t.Fatalf("a after the hold = %+v", row)
	}
}

// One transcript entry handed over on every supervisor tick must not renew the
// hold: the job that wrote it could otherwise keep the account limited for good.
func TestSameEventDoesNotRenewTheHold(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.noRefresh()
	ev := claude.LimitEvent{At: t0, ResetsAt: t0.Add(5 * time.Hour), RateLimitType: "five_hour"}
	if err := r.pool.Limited("a", ev); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(9 * time.Minute)
	if err := r.pool.Limited("a", ev); err != nil { // the next tick, same entry
		t.Fatal(err)
	}
	r.clk.Advance(2 * time.Minute)
	if row := r.row("a"); !row.Eligible {
		t.Fatalf("hold renewed by the same entry: %+v", row)
	}
}

func TestSuspiciousEventIsLogged(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.noRefresh()
	r.usage("a", 20, 20)
	r.poll()
	if err := r.pool.Limited("a", fiveHour(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.logs.String(), "not trusted") {
		t.Fatalf("a near reset warned:\n%s", r.logs.String())
	}
	if err := r.pool.Limited("a", fiveHour(7*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if l := r.logs.String(); !strings.Contains(l, "level=WARN") || !strings.Contains(l, "not trusted") || !strings.Contains(l, "used_pct=20") {
		t.Fatalf("no warning for a far reset on a low account:\n%s", l)
	}
}

func TestUnlimit(t *testing.T) {
	r := newRigNoSource(t)
	if err := r.pool.Limited("a", fiveHour(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r.row("a").Eligible {
		t.Fatal("a is not limited")
	}
	if err := r.pool.Unlimit("a"); err != nil {
		t.Fatal(err)
	}
	row := r.row("a")
	if !row.Eligible || !row.LimitedUntil.IsZero() || len(row.Windows) != 0 {
		t.Fatalf("a after unlimit = %+v", row)
	}
	if err := r.pool.Unlimit("zz"); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("Unlimit(zz) = %v", err)
	}
	cfg, _ := account.ParseConfig([]byte(twoAccounts))
	p2, _ := New(Options{Config: cfg, Materializer: &fakeMat{}, StateDir: t.TempDir(), Jobs: r.pool.o.Jobs}) // no poller
	if err := p2.Unlimit("a"); err != nil {
		t.Fatal(err)
	}
}

const oneSlot = `
pool: {enabled: true}
policy: {strategy: [next-available], concurrency: 1}
accounts:
  - {name: a, priority: 1}
  - {name: b, priority: 2}
`

func TestPicksNotYetRunningHoldTheirSlot(t *testing.T) {
	r := newRig(t, oneSlot)
	j1, j2, j3 := newJob("j1", "", job.Queued), newJob("j2", "", job.Queued), newJob("j3", "", job.Queued)
	if got, _ := r.pool.Pick(bg, j1); got != "a" {
		t.Fatalf("j1 = %q", got)
	}
	if got, _ := r.pool.Pick(bg, j1); got != "a" { // probe then start: its own slot is not counted against it
		t.Fatalf("j1 again = %q", got)
	}
	// the store does not show j1 running yet: the second job must not share a
	if got, ok := r.pool.Pick(bg, j2); !ok || got != "b" {
		t.Fatalf("j2 = %q, %v; want b", got, ok)
	}
	if got, ok := r.pool.Pick(bg, j3); ok {
		t.Fatalf("j3 = %q: both slots are taken", got)
	}
	// once the jobs are saved as running they are counted once, not twice
	j1.Account, j1.State, j2.Account, j2.State = "a", job.Running, "b", job.Running
	r.setJobs(j1, j2)
	if got, ok := r.pool.Pick(bg, j3); ok {
		t.Fatalf("j3 with both running = %q", got)
	}
	// a pick that never started releases its slot after the TTL
	r.setJobs()
	r.clk.Advance(pendingTTL + time.Second)
	if got, _ := r.pool.Pick(bg, j3); got != "a" {
		t.Fatalf("j3 after the TTL = %q", got)
	}
}

func TestStartedNeedsARealStart(t *testing.T) {
	r := newRig(t, twoAccounts)
	j := newJob("j1", "a", job.Paused)
	r.setJobs(j)
	if err := r.pool.Prefer("j1", "b", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.pool.Pick(bg, j); got != "b" { // CanResume probe
		t.Fatalf("Pick = %q", got)
	}
	j.Account = "b"
	// a process from before the pick, or one with no known start, is no start
	r.pool.Started(bg, j, t0.Add(-time.Minute))
	r.pool.Started(bg, j, time.Time{})
	if ev := r.eventList(); len(ev) != 0 {
		t.Fatalf("events = %v", ev)
	}
	r.pool.mu.Lock()
	_, kept := r.pool.prefer["j1"]
	r.pool.mu.Unlock()
	if !kept {
		t.Fatal("a probe used up the manual preference")
	}
	r.clk.Advance(time.Second)
	r.pool.Started(bg, j, r.clk.Now()) // a real start after the pick
	if ev := r.eventList(); len(ev) != 1 {
		t.Fatalf("events after a real start = %v", ev)
	}
	r.pool.mu.Lock()
	_, kept = r.pool.prefer["j1"]
	r.pool.mu.Unlock()
	if kept {
		t.Fatal("the preference outlived its start")
	}
}

func TestStrategyConfigsAreCanonicalAndBounded(t *testing.T) {
	r := newRig(t, twoAccounts)
	for _, s := range []string{"reset-soonest,best", "reset-soonest:any,best", " reset-soonest:any , best "} {
		if err := r.pool.Prefer("j1", "", s); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(r.pool.alt); n != 1 {
		t.Fatalf("spellings of one chain made %d configs", n)
	}
	names := []string{"best", "fill-first", "next-available", "round-robin", "cost-aware", "expiring-first", "reset-soonest"}
	n := 0
	for _, x := range names {
		for _, y := range names {
			if x != y {
				if err := r.pool.Prefer(fmt.Sprintf("job%d", n), "", x+","+y); err != nil {
					t.Fatal(err)
				}
				n++
			}
		}
	}
	if len(r.pool.alt) != maxAltConfigs || len(r.pool.altOrder) != maxAltConfigs {
		t.Fatalf("alt = %d, order = %d, want %d", len(r.pool.alt), len(r.pool.altOrder), maxAltConfigs)
	}
	if _, ok := r.pool.alt["best,fill-first"]; ok {
		t.Fatal("the oldest config was kept")
	}
	if _, ok := r.pool.alt["reset-soonest:any,expiring-first"]; !ok {
		t.Fatalf("the newest config is missing: %v", r.pool.altOrder)
	}
}

func TestStateOfFinishedJobsIsPruned(t *testing.T) {
	r := newRig(t, twoAccounts)
	live, gone := newJob("live", "a", job.Paused), newJob("gone", "a", job.Paused)
	r.setJobs(live, gone)
	for _, id := range []string{"live", "gone"} {
		if err := r.pool.Prefer(id, "b", ""); err != nil {
			t.Fatal(err)
		}
	}
	r.pool.mu.Lock()
	r.pool.lastSwitch["live"], r.pool.lastSwitch["gone"] = t0, t0
	r.pool.mu.Unlock()
	r.pool.Exited(bg, gone, t0)
	r.clk.Advance(2 * pruneGrace)
	r.setJobs(live) // gone finished
	r.row("a")      // Table prunes
	r.pool.mu.Lock()
	defer r.pool.mu.Unlock()
	if _, ok := r.pool.prefer["gone"]; ok {
		t.Error("preference of a finished job kept")
	}
	if _, ok := r.pool.lastSwitch["gone"]; ok {
		t.Error("switch time of a finished job kept")
	}
	if _, ok := r.pool.exited["gone"]; ok {
		t.Error("exit record of a finished job kept")
	}
	if _, ok := r.pool.prefer["live"]; !ok {
		t.Error("preference of a live job dropped")
	}
	if _, ok := r.pool.lastSwitch["live"]; !ok {
		t.Error("switch time of a live job dropped")
	}
}

func TestManualRefreshIsCappedPerAccount(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.usage("a", 10, 10)
	r.usage("b", 10, 10)
	for i := 0; i < MaxManualRefreshes; i++ {
		r.clk.Advance(time.Minute) // past the poller's own spacing
		if err := r.pool.Refresh(bg, "a"); err != nil {
			t.Fatalf("refresh %d: %v", i, err)
		}
	}
	r.clk.Advance(time.Minute)
	var rl *RefreshLimitError
	err := r.pool.Refresh(bg, "a")
	if !errors.As(err, &rl) || rl.After <= 0 || rl.After > time.Hour || !strings.Contains(err.Error(), "4 per hour") {
		t.Fatalf("5th refresh = %v", err)
	}
	reads := r.src.reads
	if err := r.pool.Refresh(bg, "a"); !errors.As(err, &rl) || r.src.reads != reads {
		t.Fatalf("over the cap the source was asked: %v", err)
	}
	// the cap is per account
	if err := r.pool.Refresh(bg, "b"); err != nil {
		t.Fatalf("refresh of b: %v", err)
	}
	// an hour after the first call there is room again
	r.clk.Advance(time.Hour)
	if err := r.pool.Refresh(bg, "a"); err != nil {
		t.Fatalf("refresh after the hour: %v", err)
	}
}

func TestLoadStateRefusesFIFOAndForeignFiles(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo.json")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("no FIFOs here:", err)
	}
	done := make(chan error, 1)
	go func() { _, err := loadState(fifo); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("FIFO = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("loadState blocked on a FIFO")
	}
	// a 0400 file is refused too: the file must be exactly 0600
	ro := filepath.Join(dir, "ro.json")
	if err := os.WriteFile(ro, []byte(`{"version":1}`), 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := loadState(ro); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("0400 = %v", err)
	}
	// the owner check passes for our own file
	own := filepath.Join(dir, "own.json")
	if err := os.WriteFile(own, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(own)
	if !ownedByEuid(fi) {
		t.Fatal("own file reported as foreign")
	}
	if _, err := loadState(own); err != nil {
		t.Fatal(err)
	}
}
