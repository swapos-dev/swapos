package supervisor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

// flakyRuntime fails the operations listed in fail with the given error and
// counts every attempt.
type flakyRuntime struct {
	*fakeRuntime
	fail  map[string]error
	tried map[string]int
}

func (r *flakyRuntime) try(op string, ok func() error) error {
	r.tried[op]++
	if err := r.fail[op]; err != nil {
		return err
	}
	return ok()
}

func (r *flakyRuntime) Start(ctx context.Context, j *job.Job) error {
	return r.try("start", func() error { return r.fakeRuntime.Start(ctx, j) })
}
func (r *flakyRuntime) Restart(ctx context.Context, j *job.Job) error {
	return r.try("restart", func() error { return r.fakeRuntime.Restart(ctx, j) })
}
func (r *flakyRuntime) Nudge(ctx context.Context, j *job.Job) error {
	return r.try("nudge", func() error { return r.fakeRuntime.Nudge(ctx, j) })
}
func (r *flakyRuntime) Handoff(ctx context.Context, j *job.Job) error {
	return r.try("handoff", func() error { return r.fakeRuntime.Handoff(ctx, j) })
}
func (r *flakyRuntime) Stop(ctx context.Context, j *job.Job) error {
	return r.try("stop", func() error { return r.fakeRuntime.Stop(ctx, j) })
}

var errFlaky = errors.New("cwd not confirmed")

func flaky(e *env) *flakyRuntime {
	rt := &flakyRuntime{fakeRuntime: e.rt, fail: map[string]error{}, tried: map[string]int{}}
	e.sup = New(DefaultConfig(), e.store, e.clk, e.probe, rt, e.nt)
	return rt
}

// hasEvent reports whether the job has an event of kind that contains sub.
func hasEvent(e *env, id, kind, sub string) bool {
	e.t.Helper()
	events, err := e.store.Events(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Kind == kind && strings.Contains(ev.Detail, sub) {
			return true
		}
	}
	return false
}

// pass advances the clock by d and ticks; launch errors are expected.
func (e *env) pass(d time.Duration) {
	e.clk.Advance(d)
	_ = e.sup.Tick(e.ctx)
}

func (e *env) job(id string) *job.Job {
	e.t.Helper()
	j, err := e.store.Get(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

func (e *env) failures(id string) int {
	e.t.Helper()
	n, _, err := e.sup.launchFailures(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) queue(id string) {
	e.t.Helper()
	if _, err := e.sup.Submit(e.ctx, Spec{ID: id, ParentID: "parent"}); err != nil {
		e.t.Fatal(err)
	}
}

func TestLaunchDelayDoublesUpToTheMaximum(t *testing.T) {
	s := New(Config{LaunchBackoff: time.Second, LaunchBackoffMax: 5 * time.Second}, nil, nil, nil, nil, nil)
	for n, want := range []time.Duration{1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 4: 5 * time.Second, 60: 5 * time.Second} {
		if want != 0 && s.launchDelay(n) != want {
			t.Errorf("launchDelay(%d) = %s, want %s", n, s.launchDelay(n), want)
		}
	}
}

func TestFailedStartBacksOffAndFailsTheJobAtTheCap(t *testing.T) {
	e := newEnv(t)
	rt := flaky(e)
	rt.fail["start"] = errFlaky
	e.queue("a")
	e.pass(0)
	cfg := DefaultConfig()
	for n := 1; n < cfg.MaxLaunchFailures; n++ {
		if rt.tried["start"] != n || e.failures("a") != n || e.state("a") != job.Queued {
			t.Fatalf("after failure %d: %d starts, %d counted, %s", n, rt.tried["start"], e.failures("a"), e.state("a"))
		}
		wait := e.sup.launchDelay(n)
		e.pass(wait - time.Second)
		if rt.tried["start"] != n {
			t.Fatalf("failure %d: launched again before %s", n, wait)
		}
		e.pass(time.Second)
	}
	j := e.job("a")
	if j.State != job.Failed || !strings.Contains(j.Reason, fmt.Sprintf("launch failed %d times in a row", cfg.MaxLaunchFailures)) {
		t.Fatalf("job %s %q", j.State, j.Reason)
	}
	// The error is on the job's own timeline and goes no further.
	if !hasEvent(e, "a", job.EvLaunchFailed, errFlaky.Error()) {
		t.Error("the error is not in the timeline")
	}
	if hasEvent(e, "parent", job.EvChild, errFlaky.Error()) || e.nt.has(errFlaky.Error()) {
		t.Error("the error reached the parent")
	}
	if rt.tried["stop"] != 1 {
		t.Errorf("%d stops, want what the attempts left behind stopped once", rt.tried["stop"])
	}
	e.pass(time.Hour)
	if rt.tried["start"] != cfg.MaxLaunchFailures {
		t.Errorf("%d starts after the job failed", rt.tried["start"])
	}
	// A retry is a new run: the count starts over.
	if err := e.sup.Retry(e.ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if n := e.failures("a"); n != 0 {
		t.Fatalf("%d failures after retry", n)
	}
	e.pass(0)
	if rt.tried["start"] != cfg.MaxLaunchFailures+1 || e.failures("a") != 1 {
		t.Fatalf("%d starts, %d counted", rt.tried["start"], e.failures("a"))
	}
}

// A job whose launch is backing off must not hold a slot of the running cap.
func TestBackingOffJobLeavesTheSlotToOthers(t *testing.T) {
	e := newEnv(t)
	rt := flaky(e)
	cfg := DefaultConfig()
	cfg.MaxRunning = 1
	e.sup = New(cfg, e.store, e.clk, e.probe, rt, e.nt)
	rt.fail["start"] = errFlaky
	e.queue("a")
	e.pass(0)
	delete(rt.fail, "start")
	e.clk.Advance(time.Second)
	e.queue("b")
	e.pass(0)
	if e.state("a") != job.Queued || e.state("b") != job.Running {
		t.Fatalf("a %s, b %s", e.state("a"), e.state("b"))
	}
}

func TestLaunchFailureCountSurvivesARestartAndResetsOnSuccess(t *testing.T) {
	e := newEnv(t)
	rt := flaky(e)
	rt.fail["start"] = errFlaky
	e.queue("a")
	e.pass(0)
	e.pass(time.Hour)
	st, err := job.Open(e.path) // a new daemon over the same database
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e.store = st
	e.sup = New(DefaultConfig(), st, e.clk, e.probe, rt, e.nt)
	if n := e.failures("a"); n != 2 {
		t.Fatalf("%d failures after reopening, want 2", n)
	}
	e.pass(time.Second)
	if rt.tried["start"] != 2 {
		t.Fatalf("the backoff was lost: %d starts", rt.tried["start"])
	}
	delete(rt.fail, "start")
	e.pass(time.Hour)
	if e.state("a") != job.Running || e.failures("a") != 0 {
		t.Fatalf("%s with %d failures", e.state("a"), e.failures("a"))
	}
}

// A reason quoting a transition must not start the count over.
func TestLaunchFailureCountIgnoresTextInReasons(t *testing.T) {
	e := newEnv(t)
	now := e.clk.Now()
	j := &job.Job{ID: "a", State: job.Queued, CreatedAt: now}
	if err := e.store.Save(e.ctx, j,
		job.Event{JobID: "a", At: now, Kind: job.EvLaunchFailed, Detail: "n=3 max=8 error: x"},
		job.Event{JobID: "a", At: now, Kind: job.EvState, Detail: "running → stalled: failed → queued: no"},
		job.Event{JobID: "a", At: now, Kind: job.EvChild, Detail: "b: failed → queued: no"}); err != nil {
		t.Fatal(err)
	}
	if n := e.failures("a"); n != 3 {
		t.Fatalf("%d failures, want 3", n)
	}
}

func TestNoAccountIsNotALaunchFailure(t *testing.T) {
	e := newEnv(t)
	rt := flaky(e)
	rt.fail["start"] = fmt.Errorf("pool: %w", ErrNoAccount)
	e.queue("a")
	for range 3 * DefaultConfig().MaxLaunchFailures {
		e.pass(time.Second)
	}
	if e.state("a") != job.Queued || e.failures("a") != 0 || rt.tried["start"] != 3*DefaultConfig().MaxLaunchFailures {
		t.Fatalf("%s, %d counted, %d starts", e.state("a"), e.failures("a"), rt.tried["start"])
	}
}

// Every way of launching an agent is counted and backs off.
func TestEveryLaunchPathIsCounted(t *testing.T) {
	// waiting parks a started job until a reset time that has passed.
	waiting := func(e *env, _ *flakyRuntime) {
		j := e.job("a")
		for _, to := range []job.State{job.SuspendedLimit, job.WaitingReset} {
			if _, err := j.Transition(to, "limit", e.clk.Now()); err != nil {
				e.t.Fatal(err)
			}
		}
		j.ResetAt = e.clk.Now().Add(-time.Hour)
		if err := e.store.Save(e.ctx, j); err != nil {
			e.t.Fatal(err)
		}
	}
	stall := DefaultConfig().StallAfter
	for _, c := range []struct {
		op    string
		setup func(*env, *flakyRuntime)
		first time.Duration // until the first attempt
	}{
		{"start", waiting, time.Second}, // the resume of a waiting job
		{"restart", func(e *env, _ *flakyRuntime) { e.probe.obs["a"] = &Observation{} }, time.Second},
		{"nudge", func(e *env, _ *flakyRuntime) {}, stall + time.Second},
		{"handoff", func(e *env, _ *flakyRuntime) {
			j := e.job("a")
			j.Session = "s1"
			if err := e.store.Save(e.ctx, j); err != nil {
				e.t.Fatal(err)
			}
			e.probe.obs["a"] = &Observation{ProcessAlive: true, ContextTokens: 95, ContextWindow: 100, HandoffReady: true}
		}, time.Second},
	} {
		t.Run(c.op, func(t *testing.T) {
			e := newEnv(t)
			e.submit(Spec{ID: "a"})
			rt := flaky(e)
			c.setup(e, rt)
			rt.fail[c.op] = errFlaky
			before := rt.tried[c.op]
			e.pass(c.first)
			if got := rt.tried[c.op] - before; got != 1 || e.failures("a") != 1 {
				t.Fatalf("%d attempts, %d counted (%s)", got, e.failures("a"), e.state("a"))
			}
			// A dead agent is restarted after a failed nudge: that waits too.
			if c.op == "nudge" {
				e.probe.obs["a"] = &Observation{}
			}
			launches := rt.tried["start"] + rt.tried["restart"] + rt.tried["nudge"] + rt.tried["handoff"]
			e.pass(DefaultConfig().LaunchBackoff - time.Second)
			if got := rt.tried["start"] + rt.tried["restart"] + rt.tried["nudge"] + rt.tried["handoff"]; got != launches {
				t.Fatalf("launched during the backoff: %v", rt.tried)
			}
		})
	}
}

func TestRepeatedRestartFailuresFailAnActiveJob(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	rt := flaky(e)
	rt.fail["restart"], rt.fail["stop"] = errFlaky, errors.New("tree survives")
	e.probe.obs["a"] = &Observation{}
	max := DefaultConfig().MaxLaunchFailures
	for range max {
		e.pass(DefaultConfig().LaunchBackoffMax)
	}
	// Something may still run: the job is not declared failed.
	if e.state("a") != job.Running || e.failures("a") != max {
		t.Fatalf("%s with %d failures", e.state("a"), e.failures("a"))
	}
	delete(rt.fail, "stop")
	e.pass(DefaultConfig().LaunchBackoffMax)
	if e.state("a") != job.Failed {
		t.Fatalf("job is %s", e.state("a"))
	}
}

// A restart that succeeds ends the run of failures.
func TestSuccessfulRestartResetsTheCount(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	rt := flaky(e)
	rt.fail["restart"] = errFlaky
	e.probe.obs["a"] = &Observation{}
	e.pass(time.Second)
	delete(rt.fail, "restart")
	e.pass(time.Hour)
	if rt.tried["restart"] != 2 || e.failures("a") != 0 || e.job("a").Restarts != 1 {
		t.Fatalf("%d attempts, %d counted, %d restarts", rt.tried["restart"], e.failures("a"), e.job("a").Restarts)
	}
}
