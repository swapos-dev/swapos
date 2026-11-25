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

// A job whose agent exited 0 is done even when Stop failed, but the failure is
// returned by the tick (and so logged), not swallowed: something may still run
// and the runtime's reaper has to keep looking at it.
func TestDoneJobReportsAFailedStop(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	rt := &failingStop{fakeRuntime: e.rt, err: errors.New("cgroup not empty: tool outlived the kill")}
	e.sup = New(DefaultConfig(), e.store, e.clk, e.probe, rt, e.nt)
	o := e.obs("a")
	o.ProcessAlive, o.ExitedOK = false, true

	err := e.sup.Tick(e.ctx)
	if err == nil || !strings.Contains(err.Error(), "stop finished job a") || !strings.Contains(err.Error(), "tool outlived the kill") {
		t.Fatalf("tick err = %v, want the Stop failure", err)
	}
	if st := e.state("a"); st != job.Done {
		t.Fatalf("state = %s, want done", st)
	}
	if rt.stops != 1 {
		t.Fatalf("stops = %d", rt.stops)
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
