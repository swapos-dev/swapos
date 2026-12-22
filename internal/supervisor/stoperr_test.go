package supervisor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/job"
)

// failingStop is a runtime whose Stop cannot empty the job's cgroup.
type failingStop struct {
	*fakeRuntime
	err   error
	stops int
}

func (r *failingStop) Stop(context.Context, *job.Job) error { r.stops++; return r.err }

// A job whose agent exited 0 is not done while Stop cannot confirm that nothing
// of it runs. The failure is returned by the tick (and so logged), recorded once,
// and the stop is tried again.
func TestDoneJobReportsAFailedStop(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	rt := &failingStop{fakeRuntime: e.rt, err: errors.New("cgroup not empty: tool outlived the kill")}
	e.sup = New(DefaultConfig(), e.store, e.clk, e.probe, rt, e.nt)
	o := e.obs("a")
	o.ProcessAlive, o.ExitedOK = false, true

	err := e.sup.Tick(e.ctx)
	if err == nil || !strings.Contains(err.Error(), "stop job a before it becomes done") || !strings.Contains(err.Error(), "tool outlived the kill") {
		t.Fatalf("tick err = %v, want the Stop failure", err)
	}
	for range 3 {
		_ = e.sup.Tick(e.ctx)
	}
	if st := e.state("a"); st != job.Running {
		t.Fatalf("state = %s, want running until the stop works", st)
	}
	if rt.stops != 4 {
		t.Fatalf("stops = %d", rt.stops)
	}
	events, err := e.store.Events(e.ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range events {
		if ev.Kind == job.EvStopFailed {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d stop.failed events, want one", n)
	}
	rt.err = nil
	e.tick()
	if st := e.state("a"); st != job.Done {
		t.Fatalf("state = %s, want done", st)
	}
}

func TestDoneJobWithCleanStopHasNoError(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	o := e.obs("a")
	o.ProcessAlive, o.ExitedOK = false, true
	e.tick() // fails the test on any error
	if st := e.state("a"); st != job.Done {
		t.Fatalf("state = %s", st)
	}
}
