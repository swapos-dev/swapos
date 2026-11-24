package supervisor

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
)

type fakeProbe struct{ obs map[string]*Observation }

func (p *fakeProbe) Observe(_ context.Context, j *job.Job) (Observation, error) {
	if o, ok := p.obs[j.ID]; ok {
		return *o, nil
	}
	return Observation{ProcessAlive: true}, nil
}

type fakeRuntime struct {
	calls     []string
	canResume bool
	handoffs  int
}

func (r *fakeRuntime) rec(op string, j *job.Job) error {
	r.calls = append(r.calls, op+":"+j.ID)
	return nil
}
func (r *fakeRuntime) Start(_ context.Context, j *job.Job) error   { return r.rec("start", j) }
func (r *fakeRuntime) Nudge(_ context.Context, j *job.Job) error   { return r.rec("nudge", j) }
func (r *fakeRuntime) Restart(_ context.Context, j *job.Job) error { return r.rec("restart", j) }
func (r *fakeRuntime) Stop(_ context.Context, j *job.Job) error    { return r.rec("stop", j) }
func (r *fakeRuntime) CanResume(context.Context, *job.Job) bool    { return r.canResume }
func (r *fakeRuntime) Handoff(_ context.Context, j *job.Job) error {
	r.handoffs++
	j.Session = fmt.Sprintf("s%d", r.handoffs+1)
	return r.rec("handoff", j)
}

func (r *fakeRuntime) count(op string) int {
	n := 0
	for _, c := range r.calls {
		if strings.HasPrefix(c, op+":") {
			n++
		}
	}
	return n
}

type fakeNotifier struct{ got []string }

func (n *fakeNotifier) Notify(_ context.Context, parent string, e job.Event) error {
	n.got = append(n.got, parent+"<-"+e.JobID+":"+e.Kind+":"+e.Detail)
	return nil
}

func (n *fakeNotifier) has(sub string) bool {
	for _, g := range n.got {
		if strings.Contains(g, sub) {
			return true
		}
	}
	return false
}

type env struct {
	t     *testing.T
	ctx   context.Context
	clk   *clock.Fake
	store *job.Store
	probe *fakeProbe
	rt    *fakeRuntime
	nt    *fakeNotifier
	sup   *Supervisor
	path  string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jobs.db")
	st, err := job.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &env{t: t, ctx: context.Background(), clk: clock.NewFake(time.Unix(1_800_000_000, 0).UTC()),
		store: st, probe: &fakeProbe{obs: map[string]*Observation{}}, rt: &fakeRuntime{}, nt: &fakeNotifier{}, path: path}
	e.sup = New(DefaultConfig(), st, e.clk, e.probe, e.rt, e.nt)
	return e
}

// submit queues a child of "parent" and starts it with one Tick.
func (e *env) submit(sp Spec) {
	e.t.Helper()
	if sp.ParentID == "" {
		sp.ParentID = "parent"
	}
	if _, err := e.sup.Submit(e.ctx, sp); err != nil {
		e.t.Fatal(err)
	}
	e.tick()
	if st := e.state(sp.ID); st != job.Running {
		e.t.Fatalf("job %s should be running after first tick, is %s", sp.ID, st)
	}
}

func (e *env) tick() {
	e.t.Helper()
	if err := e.sup.Tick(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

// step advances the clock by d and ticks.
func (e *env) step(d time.Duration) { e.clk.Advance(d); e.tick() }

func (e *env) state(id string) job.State {
	e.t.Helper()
	j, err := e.store.Get(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return j.State
}

func (e *env) obs(id string) *Observation {
	o := &Observation{ProcessAlive: true}
	e.probe.obs[id] = o
	return o
}

func TestStallNudgeRestartThenFail(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	e.obs("a") // alive, never makes progress

	e.step(10 * time.Minute)
	if e.state("a") != job.Stalled || e.rt.count("nudge") != 1 {
		t.Fatalf("want stalled+nudge, got %s %v", e.state("a"), e.rt.calls)
	}
	for i := 1; i <= 3; i++ {
		e.step(10 * time.Minute) // nudge did not help → restart
		if e.state("a") != job.Running || e.rt.count("restart") != i {
			t.Fatalf("round %d: want running after restart %d, got %s %v", i, i, e.state("a"), e.rt.calls)
		}
		e.step(10 * time.Minute) // stalls again → nudge
		if e.state("a") != job.Stalled {
			t.Fatalf("round %d: want stalled, got %s", i, e.state("a"))
		}
	}
	e.step(10 * time.Minute)
	if e.state("a") != job.Failed || e.rt.count("stop") != 1 {
		t.Fatalf("want failed after 3 restarts, got %s %v", e.state("a"), e.rt.calls)
	}
	if !e.nt.has("parent<-a:state:stalled → failed") {
		t.Fatalf("parent not told about failure: %v", e.nt.got)
	}
	evs, _ := e.store.Events(e.ctx, "parent")
	if len(evs) == 0 {
		t.Fatal("parent timeline has no child events")
	}
}

func TestProgressAfterNudgeReturnsToRunning(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	o := e.obs("a")
	e.step(10 * time.Minute)
	if e.state("a") != job.Stalled {
		t.Fatalf("want stalled, got %s", e.state("a"))
	}
	e.clk.Advance(time.Minute)
	o.LastProgress = e.clk.Now()
	e.tick()
	if e.state("a") != job.Running || e.rt.count("restart") != 0 {
		t.Fatalf("want running without restart, got %s %v", e.state("a"), e.rt.calls)
	}
}

func TestBusyToolIsNotAStallUntilToolTimeout(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "build"})
	o := e.obs("build")
	o.ToolRunning, o.Busy, o.ToolStartedAt = true, true, e.clk.Now()

	e.step(20 * time.Minute)
	if e.state("build") != job.Running {
		t.Fatalf("busy build must not stall at 20m, got %s", e.state("build"))
	}
	e.step(11 * time.Minute) // 31m > tool timeout
	if e.state("build") != job.Stalled {
		t.Fatalf("want stalled after tool timeout, got %s", e.state("build"))
	}
}

func TestWaitingOnChildIsNotAStall(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "cmd"})
	e.obs("cmd").WaitingOnChild = true
	e.step(45 * time.Minute)
	if e.state("cmd") != job.Running || e.rt.count("nudge") != 0 {
		t.Fatalf("waiting on a child is not a stall: %s %v", e.state("cmd"), e.rt.calls)
	}
}

func TestLimitWaitsForResetThenResumes(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	o := e.obs("a")
	o.LimitHit, o.ResetAt = true, e.clk.Now().Add(time.Hour)

	e.step(time.Minute)
	if e.state("a") != job.SuspendedLimit {
		t.Fatalf("want suspended_limit, got %s", e.state("a"))
	}
	delete(e.probe.obs, "a")
	e.step(time.Minute)
	if e.state("a") != job.WaitingReset {
		t.Fatalf("want waiting_reset, got %s", e.state("a"))
	}
	e.step(30 * time.Minute) // probe says no account free
	if e.state("a") != job.WaitingReset {
		t.Fatalf("must keep waiting before reset, got %s", e.state("a"))
	}
	e.step(31 * time.Minute) // past reset (+60m) + margin (2m)
	if e.state("a") != job.Running || e.rt.count("start") != 2 {
		t.Fatalf("want resumed after reset, got %s %v", e.state("a"), e.rt.calls)
	}
	if !e.nt.has("waiting_reset → running: limit reset") {
		t.Fatalf("parent not told about resume: %v", e.nt.got)
	}
}

func TestEarlyResumeWhenAnAccountFrees(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	o := e.obs("a")
	o.LimitHit, o.ResetAt = true, e.clk.Now().Add(5*time.Hour)
	e.step(time.Minute)
	delete(e.probe.obs, "a")
	e.step(time.Minute) // → waiting_reset, first probe: no account
	e.rt.canResume = true
	e.step(5 * time.Minute)
	if e.state("a") != job.Running {
		t.Fatalf("want early resume, got %s", e.state("a"))
	}
}

func TestExpectedDurationNotifiesThenOverruns(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a", ExpectedDuration: time.Hour})
	o := e.obs("a")
	keepBusy := func(d time.Duration) {
		for i := time.Duration(0); i < d; i += 5 * time.Minute {
			e.clk.Advance(5 * time.Minute)
			o.LastProgress = e.clk.Now()
			e.tick()
		}
	}
	keepBusy(90 * time.Minute)
	if e.state("a") != job.Running || !e.nt.has(job.EvExpected) {
		t.Fatalf("want running + 1.5x notice, got %s %v", e.state("a"), e.nt.got)
	}
	keepBusy(30 * time.Minute)
	if e.state("a") != job.Overrun {
		t.Fatalf("want overrun at 2x, got %s", e.state("a"))
	}
	n := 0
	for _, g := range e.nt.got {
		if strings.Contains(g, job.EvExpected) {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("1.5x notice must be sent once, got %d", n)
	}
}

func TestMaxRuntimeStopsTheJob(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a", MaxRuntime: time.Hour})
	o := e.obs("a")
	for i := 0; i < 12; i++ {
		e.clk.Advance(5 * time.Minute)
		o.LastProgress = e.clk.Now()
		e.tick()
	}
	if e.state("a") != job.Failed || e.rt.count("stop") != 1 {
		t.Fatalf("want stopped at max runtime, got %s %v", e.state("a"), e.rt.calls)
	}
}

func TestReconcileRestartsJobsAfterDaemonRestart(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "alive"})
	e.submit(Spec{ID: "dead"})
	e.store.Close()

	// New daemon process: same database, fresh supervisor.
	st, err := job.Open(e.path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	probe := &fakeProbe{obs: map[string]*Observation{"dead": {ProcessAlive: false}}}
	rt := &fakeRuntime{}
	sup := New(DefaultConfig(), st, e.clk, probe, rt, &fakeNotifier{})
	if err := sup.Reconcile(e.ctx); err != nil {
		t.Fatal(err)
	}
	if rt.count("restart") != 1 || rt.calls[0] != "restart:dead" {
		t.Fatalf("only the dead job must be restarted: %v", rt.calls)
	}
	evs, _ := st.Events(e.ctx, "dead")
	if evs[len(evs)-1].Kind != job.EvReconciled {
		t.Fatalf("want reconciled event, got %+v", evs[len(evs)-1])
	}
}

func TestCrashedProcessIsRestarted(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	e.obs("a").ProcessAlive = false
	e.step(time.Minute)
	if e.rt.count("restart") != 1 || e.state("a") != job.Running {
		t.Fatalf("want restart after crash, got %s %v", e.state("a"), e.rt.calls)
	}
}

func TestMaxRunningQueuesExtraJobs(t *testing.T) {
	e := newEnv(t)
	e.sup.cfg.MaxRunning = 1
	for _, id := range []string{"a", "b"} {
		if _, err := e.sup.Submit(e.ctx, Spec{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	e.tick()
	if e.state("a") != job.Running || e.state("b") != job.Queued {
		t.Fatalf("want a running, b queued; got %s %s", e.state("a"), e.state("b"))
	}
	if err := e.sup.Cancel(e.ctx, "a", "done by user"); err != nil {
		t.Fatal(err)
	}
	e.tick()
	if e.state("b") != job.Running {
		t.Fatalf("b should start once a slot is free, got %s", e.state("b"))
	}
}
