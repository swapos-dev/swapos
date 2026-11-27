package claude

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/cgroup"
	"github.com/swapos-dev/swapos/internal/job"
)

// leaseRec stands in for creds.Materializer.Acquire: every Acquire gets its own
// release closure and the test checks each is called at most once and, in the
// end, exactly once.
type leaseRec struct {
	mu       sync.Mutex
	acquired int
	calls    []int // per Acquire: how often its release ran
	accounts []string
	fail     error
	relErr   error
	dir      string
	pf       *popFactory
}

func (l *leaseRec) acquire(_ context.Context, account string) (string, func() error, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fail != nil {
		return "", nil, l.fail
	}
	n := len(l.calls)
	l.calls = append(l.calls, 0)
	l.acquired++
	l.accounts = append(l.accounts, account)
	return l.dir, func() error {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.calls[n]++
		return l.relErr
	}, nil
}

func (l *leaseRec) state() (acquired int, releases []int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.acquired, append([]int(nil), l.calls...)
}

func (l *leaseRec) waitReleased(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, rel := l.state(); len(rel) == n && allOnce(rel) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	a, rel := l.state()
	t.Fatalf("acquired %d, releases %v, want %d acquires each released once", a, rel, n)
}

func allOnce(rel []int) bool {
	for _, c := range rel {
		if c != 1 {
			return false
		}
	}
	return true
}

// popCgroup is a fake cgroup whose "populated" flag can be flipped from the test
// while the runtime reads it.
type popCgroup struct {
	*fakeCgroup
	pop      atomic.Bool
	failWait atomic.Bool // WaitEmpty reports the cgroup never emptied
	onKill   func()      // what a kill does to the fake tree
}

func (c *popCgroup) Kill() error {
	if c.onKill != nil {
		c.onKill()
	}
	return c.fakeCgroup.Kill()
}

func (c *popCgroup) Populated() (bool, error) { return c.pop.Load(), nil }

func (c *popCgroup) WaitEmpty(ctx context.Context) error {
	if c.failWait.Load() {
		return errors.New("cgroup still populated")
	}
	return c.fakeCgroup.WaitEmpty(ctx)
}

type popFactory struct {
	inner  *fakeFactory
	mu     sync.Mutex
	groups map[string]*popCgroup
}

func (p *popFactory) Lookup(name string) (Cgroup, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	g, ok := p.groups[name]
	if !ok {
		return nil, false, nil
	}
	return g, true, nil
}

func (p *popFactory) Create(name string, lim cgroup.Limits) (Cgroup, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if g, ok := p.groups[name]; ok {
		return g, nil
	}
	inner, err := p.inner.Create(name, lim)
	if err != nil {
		return nil, err
	}
	g := &popCgroup{fakeCgroup: inner.(*fakeCgroup)}
	p.groups[name] = g
	return g, nil
}

func (p *popFactory) populate(name string, v bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.groups[name].pop.Store(v)
}

func leaseFixture(t *testing.T) (*rtFixture, *leaseRec) {
	t.Helper()
	f := newFixture(t)
	lr := &leaseRec{dir: f.cfgDir}
	f.rt.cfg.Acquire = lr.acquire
	lr.pf = &popFactory{inner: f.cgs, groups: map[string]*popCgroup{}}
	f.rt.cfg.Cgroups = lr.pf
	return f, lr
}

func TestLeaseAcquiredPerLaunchReleasedWhenTreeIsGone(t *testing.T) {
	f, lr := leaseFixture(t)
	j := &job.Job{ID: "job1"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if a, rel := lr.state(); a != 1 || len(rel) != 1 || rel[0] != 0 {
		t.Fatalf("while running: acquired %d releases %v", a, rel)
	}
	if sp, _ := f.starter.last(); lastEnv(sp.Env)["CLAUDE_CONFIG_DIR"] != f.cfgDir {
		t.Fatalf("the agent must run with the acquired config dir, env %v", sp.Env)
	}
	_, p := f.starter.last()
	p.finish() // the agent exits and its cgroup is empty
	lr.waitReleased(t, 1)
}

func TestLeaseHeldWhileOrphanedToolsRun(t *testing.T) {
	f, lr := leaseFixture(t)
	j := &job.Job{ID: "job1"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	lr.pf.populate("job1", true) // a tool outlives the agent
	_, p := f.starter.last()
	p.finish()
	time.Sleep(50 * time.Millisecond)
	if _, rel := lr.state(); rel[0] != 0 {
		t.Fatalf("released while the cgroup is populated: %v", rel)
	}
	if !f.rt.Alive(j) {
		t.Fatal("a populated cgroup is alive")
	}
	lr.pf.populate("job1", false)
	if f.rt.Alive(j) { // the probe sees the empty cgroup
		t.Fatal("not alive once empty")
	}
	lr.waitReleased(t, 1)
	f.rt.Alive(j) // asking again must not release again
	if _, rel := lr.state(); !allOnce(rel) {
		t.Fatalf("double release: %v", rel)
	}
}

func TestLeaseAcrossRestartAndStopPairsEveryAcquire(t *testing.T) {
	f, lr := leaseFixture(t)
	j := &job.Job{ID: "job6"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	_, p := f.starter.last()
	lr.pf.populate("job6", true)
	go func() {
		for !contains(f.rec.get(), "kill") {
			time.Sleep(2 * time.Millisecond)
		}
		lr.pf.populate("job6", false)
		p.finish()
	}()
	if err := f.rt.Restart(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	// The restart killed the tree (first lease released) and the new process
	// holds a fresh one.
	if a, rel := lr.state(); a != 2 || rel[0] != 1 || rel[1] != 0 {
		t.Fatalf("after restart: acquired %d releases %v", a, rel)
	}
	_, p2 := f.starter.last()
	p2.exitOnTE = true // the second process ends on SIGTERM
	if err := f.rt.Stop(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	lr.waitReleased(t, 2)
	// Stopping again, or a late exit notification, must not release again.
	_ = f.rt.Stop(context.Background(), j)
	f.rt.Alive(j)
	time.Sleep(20 * time.Millisecond)
	if _, rel := lr.state(); !allOnce(rel) || len(rel) != 2 {
		t.Fatalf("final releases %v", rel)
	}
}

func TestLeaseReusedByNudgeAndOtherAccountReleasesTheOld(t *testing.T) {
	f, lr := leaseFixture(t)
	j := &job.Job{ID: "job1"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	// A second launch beside the live process is refused before anything is acquired.
	if err := f.rt.Start(context.Background(), j); !errors.Is(err, ErrBusy) {
		t.Fatalf("start while running: %v", err)
	}
	if a, _ := lr.state(); a != 1 {
		t.Fatalf("a busy launch must not acquire: %d", a)
	}
	_, p := f.starter.last()
	lr.pf.populate("job1", true) // an orphan keeps the lease after the exit
	p.finish()
	time.Sleep(30 * time.Millisecond)
	// Resume of the same job on the same account reuses the lease.
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if a, rel := lr.state(); a != 1 || rel[0] != 0 {
		t.Fatalf("same account: acquired %d releases %v, want the lease reused", a, rel)
	}
	// Switch to another account: the old lease is released, a new one taken.
	_, p2 := f.starter.last()
	p2.finish()
	time.Sleep(30 * time.Millisecond)
	f.rt.cfg.Accounts = StaticAccount{Name: "acct-b", Dir: f.cfgDir}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if a, rel := lr.state(); a != 2 || rel[0] != 1 || rel[1] != 0 {
		t.Fatalf("account switch: acquired %d releases %v (%v)", a, rel, lr.accounts)
	}
}

// A nudge of a live agent gives its run copy back with the killed tree and takes
// one for the new run, also when the account changes meanwhile; a launch that
// fails after the kill leaves nothing held and nothing running, and the restart
// that follows starts exactly one agent.
func TestLeaseAcrossNudge(t *testing.T) {
	f, lr := leaseFixture(t)
	ctx := context.Background()
	j := &job.Job{ID: "job1"}
	if err := f.rt.Start(ctx, j); err != nil {
		t.Fatal(err)
	}
	_, p := f.starter.last()
	finishOnKill(f, p)
	f.rt.cfg.Accounts = StaticAccount{Name: "acct-b", Dir: f.cfgDir}
	if err := f.rt.Nudge(ctx, j); err != nil {
		t.Fatal(err)
	}
	if a, rel := lr.state(); a != 2 || rel[0] != 1 || rel[1] != 0 || j.Account != "acct-b" {
		t.Fatalf("switch: acquired %d releases %v account %s", a, rel, j.Account)
	}

	_, p2 := f.starter.last()
	finishOnKill(f, p2)
	f.rt.cfg.Accounts = StaticAccount{} // no account free at the relaunch
	if err := f.rt.Nudge(ctx, j); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("err = %v", err)
	}
	lr.waitReleased(t, 2)
	if f.rt.Alive(j) || len(f.starter.specs) != 2 {
		t.Fatalf("alive or started: %d", len(f.starter.specs))
	}
	if exited, err := f.rt.Exit(j); !exited {
		t.Fatalf("exit %v %v", exited, err)
	}

	f.rt.cfg.Accounts = StaticAccount{Name: "acct-b", Dir: f.cfgDir}
	if err := f.rt.Restart(ctx, j); err != nil {
		t.Fatal(err)
	}
	if a, rel := lr.state(); a != 3 || rel[2] != 0 || len(f.starter.specs) != 3 {
		t.Fatalf("restart: acquired %d releases %v starts %d", a, rel, len(f.starter.specs))
	}
	_, p3 := f.starter.last()
	p3.finish()
	lr.waitReleased(t, 3)
}

func TestLeaseNotHeldWhenLaunchFails(t *testing.T) {
	f, lr := leaseFixture(t)
	f.rt.cfg.JobUser = &JobUser{Name: "x", UID: 1, GID: 1}
	f.rt.cfg.JobDirs = &JobDirs{HomeRoot: t.TempDir(), StateRoot: t.TempDir(), UID: os.Getuid(), GID: os.Getgid()}
	f.rt.cfg.BaseEnv = nil // fails closed after the lease was taken
	if err := f.rt.Start(context.Background(), &job.Job{ID: "job1"}); err == nil {
		t.Fatal("must fail")
	}
	lr.waitReleased(t, 1)

	// Acquire itself failing is a plain error, nothing to release.
	g, lg := leaseFixture(t)
	lg.fail = errors.New("insecure")
	if err := g.rt.Start(context.Background(), &job.Job{ID: "job2"}); err == nil || !errors.Is(err, lg.fail) {
		t.Fatalf("err = %v", err)
	}
	if len(g.starter.specs) != 0 {
		t.Fatal("nothing may start without the run copy")
	}
}

func TestLeaseReleaseErrorIsReportedOnce(t *testing.T) {
	f, lr := leaseFixture(t)
	lr.relErr = errors.New("kept: insecure")
	var (
		mu  sync.Mutex
		got []string
	)
	f.rt.cfg.OnReleaseError = func(job, account string, err error) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, job+"/"+account+"/"+err.Error())
	}
	j := &job.Job{ID: "job1"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	_, p := f.starter.last()
	p.finish()
	lr.waitReleased(t, 1)
	_ = f.rt.Stop(context.Background(), j)
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != "job1/acct-a/kept: insecure" {
		t.Fatalf("reported %v", got)
	}
}
