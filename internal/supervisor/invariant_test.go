package supervisor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

// procRuntime knows which jobs have a running process. A launch starts one, and
// only a Stop that succeeds ends it: a launch operation that fails leaves it, as
// if nothing confirmed that it is gone.
type procRuntime struct {
	mu      sync.Mutex
	running map[string]bool
	errs    map[string]error // by operation
	calls   []string
}

func newProcRuntime() *procRuntime {
	return &procRuntime{running: map[string]bool{}, errs: map[string]error{}}
}

func (r *procRuntime) op(op string, j *job.Job, runs bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, op)
	if err := r.errs[op]; err != nil {
		return err
	}
	r.running[j.ID] = runs
	return nil
}

func (r *procRuntime) alive(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running[id]
}

func (r *procRuntime) set(op string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs[op] = err
}

func (r *procRuntime) count(op string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if c == op {
			n++
		}
	}
	return n
}

func (r *procRuntime) Start(_ context.Context, j *job.Job) error { return r.op("start", j, true) }
func (r *procRuntime) Nudge(_ context.Context, j *job.Job) error { return r.op("nudge", j, true) }
func (r *procRuntime) Restart(_ context.Context, j *job.Job) error {
	return r.op("restart", j, true)
}
func (r *procRuntime) Handoff(_ context.Context, j *job.Job) error {
	return r.op("handoff", j, true)
}
func (r *procRuntime) Stop(_ context.Context, j *job.Job) error { return r.op("stop", j, false) }
func (r *procRuntime) CanResume(context.Context, *job.Job) bool { return false }

// invariantNotifier checks the invariant at the moment of every transition of
// job a: it is told after the new state is stored.
type invariantNotifier struct {
	t  *testing.T
	rt *procRuntime
}

func (n invariantNotifier) Notify(_ context.Context, _ string, e job.Event) error {
	if to, ok := job.TransitionTarget(e.Detail); ok && e.Kind == job.EvState && !to.Active() && n.rt.alive(e.JobID) {
		n.t.Errorf("job %s has a running process after %q", e.JobID, e.Detail)
	}
	return nil
}

type invEnv struct {
	*env
	proc *procRuntime
}

// newInvEnv returns a started job "a" in the active state from.
func newInvEnv(t *testing.T, from job.State, cfg func(*Config)) invEnv {
	t.Helper()
	e := newEnv(t)
	rt := newProcRuntime()
	c := DefaultConfig()
	if cfg != nil {
		cfg(&c)
	}
	e.sup = New(c, e.store, e.clk, e.probe, rt, invariantNotifier{t, rt})
	e.submit(Spec{ID: "a", Session: "s1"})
	if from != job.Running {
		e.force("a", from)
	}
	return invEnv{e, rt}
}

// force moves a stored job through the given states, as the timers would have.
func (e *env) force(id string, states ...job.State) {
	e.t.Helper()
	j := e.job(id)
	for _, to := range states {
		ev, err := j.Transition(to, "test", e.clk.Now())
		if err != nil {
			e.t.Fatal(err)
		}
		if err := e.store.Save(e.ctx, j, ev); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *env) edit(id string, fn func(*job.Job)) {
	e.t.Helper()
	j := e.job(id)
	fn(j)
	if err := e.store.Save(e.ctx, j); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) count(id, kind string) int {
	e.t.Helper()
	events, err := e.store.Events(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, ev := range events {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

// exitScenario drives a job out of an active state.
type exitScenario struct {
	name  string
	cfg   func(*Config)
	setup func(invEnv)
	// run is one attempt; it may be repeated.
	run func(invEnv) error
}

func tickOnce(e invEnv) error { return e.sup.Tick(e.ctx) }

func observe(o Observation) func(invEnv) {
	return func(e invEnv) { c := o; e.probe.obs["a"] = &c }
}

// exitScenarios returns the ways from an active state to each other state.
func exitScenarios() map[job.State][]exitScenario {
	dead := observe(Observation{})
	deadAnd := func(fn func(invEnv)) func(invEnv) {
		return func(e invEnv) { dead(e); fn(e) }
	}
	return map[job.State][]exitScenario{
		job.SuspendedLimit: {
			{name: "limit of a live agent", setup: observe(Observation{ProcessAlive: true, LimitHit: true}), run: tickOnce},
			{name: "limit of an exited agent", setup: observe(Observation{LimitHit: true, ExitedOK: true}), run: tickOnce},
			{name: "no account for a restart", setup: deadAnd(func(e invEnv) { e.proc.set("restart", ErrNoAccount) }), run: tickOnce},
			{name: "no account for a handoff", setup: func(e invEnv) {
				observe(Observation{ProcessAlive: true, ContextTokens: 95, ContextWindow: 100, HandoffReady: true})(e)
				e.proc.set("handoff", ErrNoAccount)
			}, run: tickOnce},
		},
		job.Done: {
			{name: "exit status 0", setup: observe(Observation{ExitedOK: true}), run: tickOnce},
		},
		job.Failed: {
			{name: "max runtime", run: func(e invEnv) error { e.clk.Advance(5 * time.Hour); return e.sup.Tick(e.ctx) }},
			{name: "restart cap", setup: deadAnd(func(e invEnv) { e.edit("a", func(j *job.Job) { j.Restarts = 3 }) }), run: tickOnce},
			{name: "limit cap", cfg: func(c *Config) { c.MaxLimitStreak = 1 },
				setup: observe(Observation{ProcessAlive: true, LimitHit: true}), run: tickOnce},
			{name: "total limit cap", cfg: func(c *Config) { c.MaxLimitSuspensions = 1 },
				setup: observe(Observation{ProcessAlive: true, LimitHit: true}), run: tickOnce},
			{name: "launch failure cap", cfg: func(c *Config) { c.MaxLaunchFailures = 1 },
				setup: deadAnd(func(e invEnv) { e.proc.set("restart", errFlaky) }),
				run:   func(e invEnv) error { e.clk.Advance(time.Hour); return e.sup.Tick(e.ctx) }},
			{name: "permanent refusal", setup: deadAnd(func(e invEnv) { e.proc.set("restart", ErrPermanent) }), run: tickOnce},
			{name: "reconcile crash loop", setup: deadAnd(func(e invEnv) { e.edit("a", func(j *job.Job) { j.ReconcileRestarts = 5 }) }),
				run: func(e invEnv) error { return e.sup.Reconcile(e.ctx) }},
		},
		job.Cancelled: {
			{name: "cancel", run: func(e invEnv) error { return e.sup.Cancel(e.ctx, "a", "x") }},
			{name: "kill by a job", run: func(e invEnv) error { return e.sup.Cancel(WithActor(e.ctx, "parent"), "a", "x") }},
		},
		job.Paused: {
			{name: "pause", run: func(e invEnv) error { return e.sup.Pause(e.ctx, "a", "x") }},
		},
	}
}

// A job that is not in an active state has no running process. Every edge of the
// transition table that leaves the active states is driven here, once with a
// Stop that works and once with one that fails. A new edge fails this test until
// a scenario covers it.
func TestNoProcessAfterLeavingTheActiveStates(t *testing.T) {
	scenarios := exitScenarios()
	edges := 0
	for from, targets := range job.Transitions() {
		if !from.Active() {
			continue
		}
		for _, to := range targets {
			if to.Active() {
				continue
			}
			edges++
			if len(scenarios[to]) == 0 {
				t.Errorf("no scenario drives %s → %s", from, to)
			}
			for _, sc := range scenarios[to] {
				t.Run(strings.ReplaceAll(fmt.Sprintf("%s to %s, %s", from, to, sc.name), " ", "_"), func(t *testing.T) {
					checkExit(t, from, to, sc)
				})
				t.Run(strings.ReplaceAll(fmt.Sprintf("%s to %s, %s, stop fails", from, to, sc.name), " ", "_"), func(t *testing.T) {
					checkExitStopFails(t, from, to, sc)
				})
			}
		}
	}
	if edges == 0 {
		t.Fatal("no edges")
	}
}

func prepare(t *testing.T, from job.State, sc exitScenario) invEnv {
	e := newInvEnv(t, from, sc.cfg)
	if sc.setup != nil {
		sc.setup(e)
	}
	if !e.proc.alive("a") {
		t.Fatal("the scenario must start with a process")
	}
	return e
}

func checkExit(t *testing.T, from, to job.State, sc exitScenario) {
	e := prepare(t, from, sc)
	err := sc.run(e)
	if j := e.job("a"); j.State != to {
		t.Fatalf("state %s (%s), want %s; err %v", j.State, j.Reason, to, err)
	}
	if e.proc.alive("a") {
		t.Fatalf("a process runs in state %s", to)
	}
}

func checkExitStopFails(t *testing.T, from, to job.State, sc exitScenario) {
	e := prepare(t, from, sc)
	unkillable := errors.New("tree survives")
	e.proc.set("stop", unkillable)
	for i := range 3 {
		err := sc.run(e)
		if j := e.job("a"); j.State != from {
			t.Fatalf("attempt %d: state %s (%s), want %s unchanged", i, j.State, j.Reason, from)
		}
		if i == 0 && !errors.Is(err, unkillable) {
			t.Fatalf("err = %v, want the Stop failure", err)
		}
	}
	if n := e.count("a", job.EvStopFailed); n != 1 {
		t.Fatalf("%d stop.failed events, want one", n)
	}
	if n := e.count("a", job.EvLimit); n != 0 {
		t.Fatalf("%d limit suspensions counted for one that did not happen", n)
	}
	e.proc.set("stop", nil)
	err := sc.run(e)
	// A restart that keeps finding no account uses up the restarts meanwhile.
	if j := e.job("a"); j.State != to && !(sc.name == "no account for a restart" && j.State == job.Failed) {
		t.Fatalf("after the stop worked: %s (%s), want %s; err %v", j.State, j.Reason, to, err)
	}
	if e.proc.alive("a") {
		t.Fatal("a process still runs")
	}
}

// The states without a process that are not final: Cancel and Pause make sure
// of it all the same, and change nothing when they cannot.
func TestCancelAndPauseStopWaitingJobs(t *testing.T) {
	waits := map[job.State][]job.State{
		job.Queued:         {},
		job.SuspendedLimit: {job.Running, job.SuspendedLimit},
		job.WaitingReset:   {job.Running, job.SuspendedLimit, job.WaitingReset},
		job.Paused:         {job.Paused},
	}
	for from, targets := range job.Transitions() {
		if from.Active() || from.Terminal() {
			continue
		}
		path, ok := waits[from]
		if !ok {
			t.Errorf("state %s (to %v) is not covered", from, targets)
			continue
		}
		for _, to := range []job.State{job.Cancelled, job.Paused} {
			if !slices.Contains(targets, to) {
				if to != from {
					t.Errorf("%s → %s must be allowed", from, to)
				}
				continue
			}
			t.Run(fmt.Sprintf("%s_to_%s", from, to), func(t *testing.T) {
				e := newEnv(t)
				rt := newProcRuntime()
				e.sup = New(DefaultConfig(), e.store, e.clk, e.probe, rt, invariantNotifier{t, rt})
				e.queue("a")
				e.force("a", path...)
				rt.running["a"] = true // left behind by a bug or an earlier daemon
				op := func() error {
					if to == job.Paused {
						return e.sup.Pause(e.ctx, "a", "")
					}
					return e.sup.Cancel(e.ctx, "a", "x")
				}
				unkillable := errors.New("tree survives")
				rt.set("stop", unkillable)
				if err := op(); !errors.Is(err, unkillable) || e.state("a") != from {
					t.Fatalf("err %v, state %s", err, e.state("a"))
				}
				rt.set("stop", nil)
				if err := op(); err != nil || e.state("a") != to || rt.alive("a") {
					t.Fatalf("err %v, state %s, running %v", err, e.state("a"), rt.alive("a"))
				}
			})
		}
	}
}

// A waiting or queued job whose launches reach the cap is not failed while
// something of it may still run.
func TestLaunchCapKeepsAnInactiveJobUntilItIsStopped(t *testing.T) {
	for _, from := range []job.State{job.Queued, job.WaitingReset} {
		t.Run(string(from), func(t *testing.T) {
			e := newEnv(t)
			rt := newProcRuntime()
			c := DefaultConfig()
			c.MaxLaunchFailures = 1
			e.sup = New(c, e.store, e.clk, e.probe, rt, invariantNotifier{t, rt})
			e.queue("a")
			if from == job.WaitingReset {
				e.force("a", job.Running, job.SuspendedLimit, job.WaitingReset)
				e.edit("a", func(j *job.Job) { j.ResetAt = e.clk.Now().Add(-time.Hour) })
			}
			rt.running["a"] = true
			rt.set("start", errFlaky)
			rt.set("stop", errors.New("tree survives"))
			for range 3 {
				e.pass(time.Hour)
				if st := e.state("a"); st != from {
					t.Fatalf("state %s, want %s", st, from)
				}
			}
			if n := e.count("a", job.EvStopFailed); n != 1 {
				t.Fatalf("%d stop.failed events", n)
			}
			rt.set("stop", nil)
			e.pass(time.Hour)
			if e.state("a") != job.Failed || rt.alive("a") {
				t.Fatalf("state %s, running %v", e.state("a"), rt.alive("a"))
			}
		})
	}
}
