package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

// limitLoop drives job a through limit suspensions: the agent hits a limit as
// soon as it runs, and the pool says an account is free. step is run before each
// tick of a running job. It returns the times of the resumes.
func limitLoop(e *env, until time.Duration, step func(*Observation)) []time.Time {
	e.t.Helper()
	e.rt.canResume = true
	o := e.obs("a")
	var resumes []time.Time
	end := e.clk.Now().Add(until)
	for e.clk.Now().Before(end) && e.state("a") != job.Failed {
		before := e.rt.count("start")
		if e.state("a") == job.Running {
			o.LimitHit, o.ResetAt = true, e.clk.Now().Add(48*time.Hour)
			if step != nil {
				step(o)
			}
		}
		e.step(30 * time.Second)
		if e.rt.count("start") > before {
			resumes = append(resumes, e.clk.Now())
		}
	}
	return resumes
}

// A job that hits a limit again and again without doing anything is resumed with
// a growing delay, even though the pool says an account is free, and fails at
// the cap.
func TestLimitResumesWithoutOutputBackOffAndFail(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	resumes := limitLoop(e, 24*time.Hour, nil)
	j := e.job("a")
	if j.State != job.Failed || !strings.Contains(j.Reason, "8 times in a row without any agent output") {
		t.Fatalf("%s %q", j.State, j.Reason)
	}
	if len(resumes) != 7 {
		t.Fatalf("%d resumes, want 7", len(resumes))
	}
	// The suspension comes one tick after a resume.
	for i, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute} {
		got := resumes[i+1].Sub(resumes[i]) - 30*time.Second
		if got < want || got > want+time.Minute {
			t.Errorf("delay after suspension %d: %s, want about %s", i+2, got, want)
		}
	}
}

// Output of the run ends the row; the total still ends a job that forges it.
func TestForgedOutputEndsAtTheTotalCap(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a", MaxRuntime: 1000 * time.Hour})
	resumes := limitLoop(e, 100*time.Hour, func(o *Observation) { o.LastProgress = e.clk.Now().Add(time.Second) })
	j := e.job("a")
	if j.State != job.Failed || !strings.Contains(j.Reason, "100 times since it was queued") {
		t.Fatalf("%s %q after %d resumes", j.State, j.Reason, len(resumes))
	}
	if len(resumes) != 99 {
		t.Fatalf("%d resumes, want 99", len(resumes))
	}
	if err := e.sup.Retry(e.ctx, "a"); err != nil {
		t.Fatal(err)
	}
	c, err := e.sup.limits(e.ctx, "a")
	if err != nil || c.streak != 0 || c.total != 0 {
		t.Fatalf("after a retry: %+v, %v", c, err)
	}
}

// Output the transcript already held at the launch does not end the row.
func TestOldOutputDoesNotResetTheLimitCount(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	old := e.clk.Now().Add(-time.Second)
	limitLoop(e, 24*time.Hour, func(o *Observation) { o.LastProgress = old })
	if j := e.job("a"); j.State != job.Failed || !strings.Contains(j.Reason, "in a row") {
		t.Fatalf("%s %q", j.State, j.Reason)
	}
}

// A real limit with a long reset is waited out and does not touch max_runtime.
func TestLongLimitWaitDoesNotFailTheJob(t *testing.T) {
	for _, wait := range []time.Duration{5 * time.Hour, 6 * 24 * time.Hour} {
		e := newEnv(t)
		e.submit(Spec{ID: "a", MaxRuntime: time.Hour})
		o := e.obs("a")
		for range 3 { // and again, after it worked for a while
			e.clk.Advance(10 * time.Minute)
			o.LastProgress = e.clk.Now()
			o.LimitHit, o.ResetAt = true, e.clk.Now().Add(wait)
			e.tick()
			o.LimitHit = false
			for range 2 + int(wait/time.Hour) {
				e.step(time.Hour)
				if e.state("a") != job.WaitingReset {
					break
				}
			}
			if st := e.state("a"); st != job.Running {
				t.Fatalf("wait %s: %s (%s)", wait, st, e.job("a").Reason)
			}
			o.LastProgress = e.clk.Now()
		}
	}
}

func TestMissingAndPastResetTimesStillBackOff(t *testing.T) {
	for name, reset := range map[string]time.Duration{"missing": 0, "past": -time.Hour} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.submit(Spec{ID: "a"})
			e.rt.canResume = true
			o := e.obs("a")
			for range 400 {
				if e.state("a") == job.Running {
					o.LimitHit = true
					if reset != 0 {
						o.ResetAt = e.clk.Now().Add(reset)
					}
				}
				before := e.rt.count("start")
				e.step(30 * time.Second)
				c, err := e.sup.limits(e.ctx, "a")
				if err != nil {
					t.Fatal(err)
				}
				if e.rt.count("start") > before && e.clk.Now().Sub(c.at) < e.sup.limitDelay(c.streak) {
					t.Fatalf("resumed %s after suspension %d", e.clk.Now().Sub(c.at), c.streak)
				}
			}
			if j := e.job("a"); j.State != job.Failed {
				t.Fatalf("%s %q", j.State, j.Reason)
			}
		})
	}
}

func TestLimitDelay(t *testing.T) {
	s := New(Config{}, nil, nil, nil, nil, nil)
	for n, want := range []time.Duration{0, 0, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		if got := s.limitDelay(n); got != want {
			t.Errorf("limitDelay(%d) = %s, want %s", n, got, want)
		}
	}
}

// brokenProbe cannot read the transcript (replaced by a symlink or a FIFO).
type brokenProbe struct{}

func (brokenProbe) Observe(context.Context, *job.Job) (Observation, error) {
	return Observation{}, fs.ErrPermission
}

func TestMaxRuntimeDoesNotNeedTheProbe(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a", MaxRuntime: time.Hour})
	e.sup = New(DefaultConfig(), e.store, e.clk, brokenProbe{}, e.rt, e.nt)
	e.pass(59 * time.Minute)
	if e.state("a") != job.Running {
		t.Fatalf("%s", e.state("a"))
	}
	e.pass(time.Minute)
	if e.state("a") != job.Failed || e.rt.count("stop") != 1 {
		t.Fatalf("%s %v", e.state("a"), e.rt.calls)
	}
}

func TestMaxRuntimeDoesNotWaitForAFailingHandoff(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a", Session: "s1", MaxRuntime: time.Hour})
	rt := flaky(e)
	cfg := DefaultConfig()
	cfg.MaxLaunchFailures = 1000
	e.sup = New(cfg, e.store, e.clk, e.probe, rt, e.nt)
	rt.fail["handoff"] = errFlaky
	e.probe.obs["a"] = &Observation{ProcessAlive: true, ContextTokens: 95, ContextWindow: 100, HandoffReady: true}
	for range 5 {
		e.pass(20 * time.Minute)
	}
	if st := e.state("a"); st != job.Failed || rt.tried["handoff"] == 0 {
		t.Fatalf("%s after %d handoffs", st, rt.tried["handoff"])
	}
}

// max_runtime adds up the active spells of the job since it was queued: waiting,
// pauses and the queue do not count, a user's resume starts it over, and a new
// daemon over the same store counts the same.
func TestMaxRuntimeMeasuresActiveTime(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a", MaxRuntime: time.Hour})
	o := e.obs("a")
	work := func(d time.Duration) {
		e.clk.Advance(d)
		o.LastProgress = e.clk.Now()
		e.tick()
	}
	work(40 * time.Minute)
	o.LimitHit, o.ResetAt = true, e.clk.Now().Add(10*time.Hour)
	e.tick()
	o.LimitHit = false
	e.tick()
	e.step(11 * time.Hour)
	if e.state("a") != job.Running {
		t.Fatalf("%s (%s)", e.state("a"), e.job("a").Reason)
	}
	st, err := job.Open(e.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e.store = st
	e.sup = New(DefaultConfig(), st, e.clk, e.probe, e.rt, e.nt)
	work(19 * time.Minute)
	if e.state("a") != job.Running {
		t.Fatalf("59m active: %s (%s)", e.state("a"), e.job("a").Reason)
	}
	work(time.Minute)
	if j := e.job("a"); j.State != job.Failed || !strings.Contains(j.Reason, "max runtime") {
		t.Fatalf("60m active: %s (%s)", j.State, j.Reason)
	}
	if err := e.sup.Retry(e.ctx, "a"); err != nil {
		t.Fatal(err)
	}
	e.tick()
	work(50 * time.Minute)
	if err := e.sup.Pause(e.ctx, "a", ""); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(5 * time.Hour)
	if err := e.sup.Resume(e.ctx, "a"); err != nil {
		t.Fatal(err)
	}
	e.tick()
	work(50 * time.Minute)
	if e.state("a") != job.Running {
		t.Fatalf("%s (%s)", e.state("a"), e.job("a").Reason)
	}
}

// A running job without state events counts from StartedAt.
func TestMaxRuntimeOfAJobWithoutStateEvents(t *testing.T) {
	e := newEnv(t)
	start := e.clk.Now().Add(-2 * time.Hour)
	if err := e.store.Save(e.ctx, &job.Job{ID: "a", State: job.Running, CreatedAt: start, StartedAt: start,
		LastProgress: start, MaxRuntime: time.Hour}); err != nil {
		t.Fatal(err)
	}
	e.tick()
	if e.state("a") != job.Failed {
		t.Fatalf("%s", e.state("a"))
	}
}

func TestPauseWhileWaitingForALimit(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	o := e.obs("a")
	o.LimitHit, o.ResetAt = true, e.clk.Now().Add(time.Hour)
	e.tick()
	o.LimitHit = false
	e.tick()
	if err := e.sup.Pause(e.ctx, "a", ""); err != nil {
		t.Fatal(err)
	}
	e.step(48 * time.Hour)
	if e.state("a") != job.Paused {
		t.Fatalf("%s", e.state("a"))
	}
	if err := e.sup.Resume(e.ctx, "a"); err != nil {
		t.Fatal(err)
	}
	e.tick()
	if e.state("a") != job.Running {
		t.Fatalf("%s", e.state("a"))
	}
}

// A kill over the job socket gives up on a job that stays locked.
func TestJobKillHasABoundedLockWait(t *testing.T) {
	e := newEnv(t)
	cfg := DefaultConfig()
	cfg.KillLockWait = 20 * time.Millisecond
	e.sup = New(cfg, e.store, e.clk, e.probe, e.rt, e.nt)
	e.submit(Spec{ID: "a"})
	unlock, err := e.sup.locks.lock(e.ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(e.ctx)
	cancel() // a caller that hung up must not drop its kill
	err = recv(t, "kill", async(func() error { return e.sup.Cancel(WithActor(gone, "parent"), "a", "x") }))
	if !errors.Is(err, context.DeadlineExceeded) || e.state("a") != job.Running {
		t.Fatalf("err %v, state %s", err, e.state("a"))
	}
	unlock()
	if err := e.sup.Cancel(WithActor(gone, "parent"), "a", "x"); err != nil || e.state("a") != job.Cancelled {
		t.Fatalf("err %v, state %s", err, e.state("a"))
	}
}

// Cancel and Pause issued while a Tick is stopping a job for its limit wait for
// it and then win.
func TestControlDuringALimitSuspensionWins(t *testing.T) {
	for _, to := range []job.State{job.Cancelled, job.Paused} {
		t.Run(fmt.Sprint(to), func(t *testing.T) {
			e, rt := newGateEnv(t)
			e.submit(Spec{ID: "a"})
			e.probe.obs["a"] = &Observation{ProcessAlive: true, LimitHit: true}
			entered, release := rt.hold("stop", "a")
			ticked := async(func() error { return e.sup.Tick(e.ctx) })
			recv(t, "stop", entered)
			done := async(func() error {
				if to == job.Paused {
					return e.sup.Pause(e.ctx, "a", "")
				}
				return e.sup.Cancel(e.ctx, "a", "x")
			})
			stillBlocked(t, "control", done)
			release()
			if err := recv(t, "tick", ticked); err != nil {
				t.Fatal(err)
			}
			if err := recv(t, "control", done); err != nil {
				t.Fatal(err)
			}
			if running, launches := rt.state("a"); running || launches != 1 || e.state("a") != to {
				t.Fatalf("running %v, %d launches, %s", running, launches, e.state("a"))
			}
		})
	}
}
