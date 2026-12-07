package supervisor

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

// A pending tool call is left alone until tool_timeout even when the tree is idle
// (or cannot be measured), then nudged.
func TestIdlePendingToolWaitsForToolTimeout(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	o := e.obs("a")
	o.ToolRunning, o.ToolStartedAt = true, e.clk.Now()
	e.step(29 * time.Minute)
	if e.state("a") != job.Running || e.rt.count("nudge") != 0 {
		t.Fatalf("%s %v", e.state("a"), e.rt.calls)
	}
	e.step(time.Minute)
	if e.state("a") != job.Stalled || e.rt.count("nudge") != 1 {
		t.Fatalf("a hung tool must be caught: %s %v", e.state("a"), e.rt.calls)
	}
}

// Without a pending call, a busy tree (or one not yet measured) is waited for up
// to tool_timeout since the last progress.
func TestBackgroundActivityWaitsForToolTimeout(t *testing.T) {
	for name, set := range map[string]func(*Observation){
		"busy":    func(o *Observation) { o.Busy = true },
		"unknown": func(o *Observation) { o.ActivityPending = true },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.submit(Spec{ID: "a"})
			set(e.obs("a"))
			e.step(29 * time.Minute)
			if e.rt.count("nudge") != 0 {
				t.Fatalf("%v", e.rt.calls)
			}
			e.step(time.Minute)
			if e.rt.count("nudge") != 1 {
				t.Fatalf("%v", e.rt.calls)
			}
		})
	}
}

// failingRuntime fails the named operations.
type failingRuntime struct {
	*fakeRuntime
	errs map[string]error
}

func (r failingRuntime) Start(ctx context.Context, j *job.Job) error {
	_ = r.fakeRuntime.Start(ctx, j)
	return r.errs["start"]
}
func (r failingRuntime) Nudge(ctx context.Context, j *job.Job) error {
	_ = r.fakeRuntime.Nudge(ctx, j)
	return r.errs["nudge"]
}
func (r failingRuntime) Restart(ctx context.Context, j *job.Job) error {
	_ = r.fakeRuntime.Restart(ctx, j)
	return r.errs["restart"]
}
func (r failingRuntime) Handoff(ctx context.Context, j *job.Job) error {
	_ = r.fakeRuntime.Handoff(ctx, j)
	return r.errs["handoff"]
}

// When the agent was stopped and no account is free to resume it, the job waits
// for one, is retried until it gets it, and is never failed for that.
func TestNoAccountAfterAKillWaitsForOne(t *testing.T) {
	noAccount := fmt.Errorf("runtime: %w", ErrNoAccount)
	for _, c := range []struct {
		name     string
		op       string
		restarts int // before
		after    int
		trigger  func(*env, *Observation)
	}{
		{"nudge", "nudge", 0, 0, func(*env, *Observation) {}},
		{"nudge after the last restart", "nudge", 3, 3, func(*env, *Observation) {}},
		{"restart of a dead agent", "restart", 2, 3, func(_ *env, o *Observation) { o.ProcessAlive = false }},
		{"restart after a nudge", "restart", 2, 3, func(e *env, _ *Observation) { e.step(10 * time.Minute) }},
		{"handoff", "handoff", 0, 0, func(_ *env, o *Observation) {
			o.ContextTokens, o.ContextWindow, o.HandoffReady = 95, 100, true
		}},
		{"reconcile", "reconcile", 3, 3, func(_ *env, o *Observation) { o.ProcessAlive = false }},
	} {
		t.Run(strings.ReplaceAll(c.name, " ", "_"), func(t *testing.T) {
			e := newEnv(t)
			rt := failingRuntime{e.rt, map[string]error{}}
			e.sup = New(DefaultConfig(), e.store, e.clk, e.probe, rt, e.nt)
			e.submit(Spec{ID: "a", Session: "s1"})
			j := e.get("a")
			j.Restarts = c.restarts
			if err := e.store.Save(e.ctx, j); err != nil {
				t.Fatal(err)
			}
			o := e.obs("a")
			c.trigger(e, o)
			op := c.op
			if op == "reconcile" {
				op = "restart"
			}
			// The launch after a nudge's wait is a nudge, with its prompt.
			launch := "start"
			if c.op == "nudge" {
				launch = "nudge"
			}
			rt.errs[op], rt.errs[launch] = noAccount, noAccount
			e.clk.Advance(10 * time.Minute)
			var err error
			if c.op == "reconcile" {
				err = e.sup.Reconcile(e.ctx)
			} else {
				err = e.sup.Tick(e.ctx)
			}
			if err == nil || !strings.Contains(err.Error(), "no eligible account") {
				t.Fatalf("err = %v", err)
			}
			if j := e.get("a"); j.State != job.SuspendedLimit || j.Restarts != c.after || !j.ResetAt.IsZero() {
				t.Fatalf("%+v", j)
			}
			e.probe.obs["a"] = &Observation{ProcessAlive: false} // not looked at while waiting
			e.rt.canResume = true
			for range 5 { // the account stays busy for a while
				e.clk.Advance(5 * time.Minute)
				_ = e.sup.Tick(e.ctx)
				if st := e.state("a"); st != job.WaitingReset {
					t.Fatalf("state %s (%s)", st, e.get("a").Reason)
				}
			}
			if n := e.rt.count(launch); n < 4 {
				t.Fatalf("not retried: %v", e.rt.calls)
			}
			delete(rt.errs, launch)
			e.probe.obs["a"] = &Observation{ProcessAlive: true}
			e.step(5 * time.Minute)
			if st := e.state("a"); st != job.Running {
				t.Fatalf("state %s", st)
			}
			if c.op == "nudge" && e.rt.count("start") != 1 {
				t.Fatalf("a nudge's wait must end in a nudge: %v", e.rt.calls)
			}
		})
	}
}
