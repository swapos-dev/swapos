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

// refusingRuntime fails Start with err.
type refusingRuntime struct {
	*fakeRuntime
	err    error
	starts int
}

func (r *refusingRuntime) Start(context.Context, *job.Job) error { r.starts++; return r.err }

func TestPermanentStartErrorFailsTheJobOnce(t *testing.T) {
	e := newEnv(t)
	rt := &refusingRuntime{fakeRuntime: e.rt, err: fmt.Errorf("%w: job_user needs a cgroup", ErrPermanent)}
	e.sup = New(DefaultConfig(), e.store, e.clk, e.probe, rt, e.nt)
	if _, err := e.sup.Submit(e.ctx, Spec{ID: "a", ParentID: "parent"}); err != nil {
		t.Fatal(err)
	}
	if err := e.sup.Tick(e.ctx); !errors.Is(err, ErrPermanent) {
		t.Fatalf("tick err = %v, want it to carry the refusal", err)
	}
	j, err := e.store.Get(e.ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if j.State != job.Failed || !strings.Contains(j.Reason, "job_user needs a cgroup") {
		t.Fatalf("state %s reason %q, want failed with the reason", j.State, j.Reason)
	}
	e.step(time.Minute)
	if rt.starts != 1 {
		t.Fatalf("Start called %d times, a permanent refusal must not be retried", rt.starts)
	}
}

func TestTransientStartErrorKeepsRetrying(t *testing.T) {
	e := newEnv(t)
	rt := &refusingRuntime{fakeRuntime: e.rt, err: errors.New("disk busy")}
	e.sup = New(DefaultConfig(), e.store, e.clk, e.probe, rt, e.nt)
	if _, err := e.sup.Submit(e.ctx, Spec{ID: "a", ParentID: "parent"}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		_ = e.sup.Tick(e.ctx)
		e.clk.Advance(DefaultConfig().LaunchBackoffMax)
	}
	if st := e.state("a"); st != job.Queued || rt.starts != 3 {
		t.Fatalf("state %s after %d starts, want queued and retried", st, rt.starts)
	}
}

func TestPermanentRefusalOfAWaitingJob(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	j, _ := e.store.Get(e.ctx, "a")
	if _, err := j.Transition(job.SuspendedLimit, "limit", e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Transition(job.WaitingReset, "wait", e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	j.ResetAt = e.clk.Now().Add(-time.Hour)
	if err := e.store.Save(e.ctx, j); err != nil {
		t.Fatal(err)
	}
	rt := &refusingRuntime{fakeRuntime: e.rt, err: fmt.Errorf("%w: x", ErrPermanent)}
	e.sup = New(DefaultConfig(), e.store, e.clk, e.probe, rt, e.nt)
	e.clk.Advance(time.Hour)
	_ = e.sup.Tick(e.ctx)
	if st := e.state("a"); st != job.Failed {
		t.Fatalf("state = %s, want failed", st)
	}
}
