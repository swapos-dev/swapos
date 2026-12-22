package claude

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
)

func countOf(r *recorder, s string) (n int) {
	for _, e := range r.get() {
		if e == s {
			n++
		}
	}
	return n
}

type reapEvents struct {
	mu  sync.Mutex
	got []string
}

func (r *reapEvents) add(job, account, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, job+"/"+account+": "+detail)
}

func (r *reapEvents) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.got...)
}

// stubborn fixture: a job whose Stop failed because its cgroup did not empty. A kill
// empties it only on the n-th try (n counts every Kill call, Stop's included).
func stubbornJob(t *testing.T, emptiesOnKill int) (*rtFixture, *leaseRec, *clock.Fake, *reapEvents, *popCgroup, *job.Job) {
	t.Helper()
	f, lr := leaseFixture(t)
	clk := clock.NewFake(t0)
	f.rt.cfg.Clock = clk
	ev := &reapEvents{}
	f.rt.cfg.OnReapEvent = ev.add
	j := &job.Job{ID: "job1"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	_, p := f.starter.last()
	p.exitOnTE = true
	lr.pf.populate("job1", true)
	g := lr.pf.group("job1")
	g.failWait.Store(true)
	kills := 0
	g.onKill = func() {
		kills++
		if kills >= emptiesOnKill {
			g.pop.Store(false)
			g.failWait.Store(false)
		}
	}
	if err := f.rt.Stop(context.Background(), j); err == nil {
		t.Fatal("Stop must report that the cgroup did not empty")
	}
	return f, lr, clk, ev, g, j
}

// SWAPOS-75 b: after a failed Stop the reaper kills again, on later ticks, until the
// tree is gone; then the lease is released. One event, not one per try.
func TestReaperRetriesAFailedKillUntilTheTreeIsGone(t *testing.T) {
	f, lr, clk, ev, _, _ := stubbornJob(t, 4) // Stop's kill is the first; two retries fail
	f.rt.Reap()
	if _, rel := lr.state(); rel[0] != 0 {
		t.Fatalf("released while processes remain: %v", rel)
	}
	if n := len(ev.list()); n != 0 {
		t.Fatalf("an event before the first retry was due: %v", ev.list())
	}
	kills := func() int { return countOf(f.rec, "kill") }
	before := kills()
	for i := 0; i < 3; i++ {
		clk.Advance(reapKillGapMax + time.Second) // every retry is due
		f.rt.Reap()
	}
	if got := kills() - before; got != 3 {
		t.Fatalf("%d retried kills, want 3", got)
	}
	f.rt.Reap() // the tree is gone: the lease goes
	lr.waitReleased(t, 1)
	got := ev.list()
	if len(got) != 1 || !strings.HasPrefix(got[0], "job1/") || !strings.Contains(got[0], "retrying") {
		t.Fatalf("events = %v, want one 'retrying' event", got)
	}
	// nothing is killed any more
	b := kills()
	clk.Advance(time.Hour)
	f.rt.Reap()
	if kills() != b {
		t.Fatal("killed again after the tree was gone")
	}
}

// The retries wait between tries and stop after the bound, with one more event.
func TestReaperKillRetriesAreBounded(t *testing.T) {
	f, lr, clk, ev, g, _ := stubbornJob(t, 1<<30) // never dies
	f.rt.cfg.ReapKillTries = 3
	kills := func() int { return countOf(f.rec, "kill") }
	before := kills()
	f.rt.Reap() // not due yet (the gap has not passed)
	if kills() != before {
		t.Fatal("retried before the gap passed")
	}
	for i := 0; i < 10; i++ {
		clk.Advance(2 * time.Minute)
		f.rt.Reap()
	}
	if got := kills() - before; got != 3 {
		t.Fatalf("%d retried kills, want the bound of 3", got)
	}
	got := ev.list()
	if len(got) != 2 || !strings.Contains(got[0], "retrying") || !strings.Contains(got[1], "giving up") {
		t.Fatalf("events = %v, want retrying + giving up", got)
	}
	if _, rel := lr.state(); rel[0] != 0 {
		t.Fatalf("lease released under live processes: %v", rel)
	}
	// the lease is released when they die on their own
	g.pop.Store(false)
	f.rt.Reap()
	lr.waitReleased(t, 1)
}

// A new run of the job must never be hit by a retry meant for the old tree.
func TestReaperRetryNeverKillsANewRun(t *testing.T) {
	f, lr, clk, _, g, j := stubbornJob(t, 1<<30)
	g.pop.Store(false)
	g.failWait.Store(false)
	f.rt.Reap()
	lr.waitReleased(t, 1)
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	before := countOf(f.rec, "kill")
	clk.Advance(time.Hour)
	f.rt.Reap()
	f.rt.Reap()
	if countOf(f.rec, "kill") != before {
		t.Fatal("the reaper killed the new run")
	}
}

// A retry for a job whose group is gone must not create a group: that would bring
// the cgroup of a finished job back.
func TestReaperRetryDoesNotRecreateAFinishedJobsCgroup(t *testing.T) {
	f, lr, clk, _, _, _ := stubbornJob(t, 1<<30)
	lr.pf.mu.Lock()
	delete(lr.pf.groups, "job1") // the group was removed with the job
	lr.pf.mu.Unlock()
	f.rt.mu.Lock()
	delete(f.rt.jobs, "job1")
	delete(f.rt.leases, "job1") // finished: its lease went with it
	f.rt.mu.Unlock()

	clk.Advance(2 * time.Minute)
	f.rt.Reap()

	lr.pf.mu.Lock()
	_, back := lr.pf.groups["job1"]
	lr.pf.mu.Unlock()
	if back {
		t.Fatal("the retry created the cgroup of a finished job")
	}
	f.rt.mu.Lock()
	_, left := f.rt.killRetries["job1"]
	f.rt.mu.Unlock()
	if left {
		t.Fatal("the retry entry of a job without a group was kept")
	}
}

// After the reaper gave up, a new Stop that fails starts the retries again.
func TestReaperRetriesRestartAfterANewFailedStop(t *testing.T) {
	f, _, clk, ev, _, j := stubbornJob(t, 1<<30)
	f.rt.cfg.ReapKillTries = 1
	for i := 0; i < 5; i++ {
		clk.Advance(2 * time.Minute)
		f.rt.Reap()
	}
	f.rt.mu.Lock()
	gaveUp := f.rt.killRetries["job1"] != nil && f.rt.killRetries["job1"].gaveUp
	f.rt.mu.Unlock()
	if !gaveUp {
		t.Fatalf("the reaper did not give up: %v", ev.list())
	}
	if err := f.rt.Stop(context.Background(), j); err == nil {
		t.Fatal("Stop must fail again")
	}
	f.rt.mu.Lock()
	k := f.rt.killRetries["job1"]
	fresh := k != nil && !k.gaveUp && k.tries == 0
	f.rt.mu.Unlock()
	if !fresh {
		t.Fatal("a new failed Stop did not reset the retries")
	}
	before := countOf(f.rec, "kill")
	clk.Advance(2 * time.Minute)
	f.rt.Reap()
	if countOf(f.rec, "kill") == before {
		t.Fatal("no retry after the reset")
	}
}

// A launch marks the job before it takes the lease; no retry runs meanwhile.
func TestReaperRetrySkipsWhileALaunchIsInProgress(t *testing.T) {
	f, _ := leaseFixture(t)
	var marked bool
	inner := f.rt.cfg.Acquire
	f.rt.cfg.Acquire = func(ctx context.Context, account string) (string, func() error, error) {
		f.rt.mu.Lock()
		marked = f.rt.starting["job1"] > 0
		f.rt.mu.Unlock()
		return inner(ctx, account)
	}
	j := &job.Job{ID: "job1"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if !marked {
		t.Fatal("the job was not marked as starting before its lease was taken")
	}
	f.rt.mu.Lock()
	n := len(f.rt.starting)
	f.rt.mu.Unlock()
	if n != 0 {
		t.Fatalf("the mark outlived the launch: %d", n)
	}

	// a retry due while a launch is in progress does not kill
	f2, _, clk, _, _, _ := stubbornJob(t, 1<<30)
	f2.rt.mu.Lock()
	f2.rt.starting["job1"] = 1
	f2.rt.mu.Unlock()
	before := countOf(f2.rec, "kill")
	clk.Advance(2 * time.Minute)
	f2.rt.Reap()
	if countOf(f2.rec, "kill") != before {
		t.Fatal("killed while a launch was in progress")
	}
	f2.rt.mu.Lock()
	delete(f2.rt.starting, "job1")
	f2.rt.mu.Unlock()
	clk.Advance(2 * time.Minute)
	f2.rt.Reap()
	if countOf(f2.rec, "kill") == before {
		t.Fatal("no retry once the launch was over")
	}
}
