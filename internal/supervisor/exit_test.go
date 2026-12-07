package supervisor

import (
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/job"
)

func TestCleanExitFinishesJob(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	e.probe.obs["a"] = &Observation{ProcessAlive: false, ExitedOK: true}
	e.tick()
	if e.state("a") != job.Done {
		t.Fatalf("want done, got %s", e.state("a"))
	}
	if e.rt.count("restart") != 0 || e.rt.count("stop") != 1 {
		t.Fatalf("calls = %v", e.rt.calls)
	}
}

func TestNonZeroExitFailsAfterMaxRestarts(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	e.probe.obs["a"] = &Observation{ProcessAlive: false}
	max := e.sup.cfg.MaxRestarts
	for i := 1; i <= max; i++ {
		e.tick()
		if e.state("a") != job.Running || e.rt.count("restart") != i {
			t.Fatalf("round %d: state %s calls %v", i, e.state("a"), e.rt.calls)
		}
	}
	e.tick()
	if e.state("a") != job.Failed || e.rt.count("restart") != max {
		t.Fatalf("want failed after %d restarts, got %s %v", max, e.state("a"), e.rt.calls)
	}
	evs, err := e.store.Events(e.ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	last := evs[len(evs)-1]
	if last.Kind != job.EvState || !strings.Contains(last.Detail, "agent exited non-zero 4 times") {
		t.Errorf("last event = %+v", last)
	}
}

// A limit of an agent that already exited is a limit wait too: it uses no
// restart, however the process ended.
func TestLimitHitDeadProcessWaitsWithoutARestart(t *testing.T) {
	for _, exitedOK := range []bool{false, true} {
		e := newEnv(t)
		e.submit(Spec{ID: "a"})
		e.probe.obs["a"] = &Observation{ProcessAlive: false, ExitedOK: exitedOK, LimitHit: true}
		e.tick()
		j := e.job("a")
		if j.State != job.SuspendedLimit || j.Restarts != 0 || e.rt.count("restart") != 0 || e.rt.count("stop") != 1 {
			t.Fatalf("exitedOK=%v: %s, %d restarts, calls %v", exitedOK, j.State, j.Restarts, e.rt.calls)
		}
	}
}

func TestCrashStillRestarts(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	e.probe.obs["a"] = &Observation{ProcessAlive: false}
	e.tick()
	if e.state("a") != job.Running || e.rt.count("restart") != 1 {
		t.Fatalf("state %s calls %v", e.state("a"), e.rt.calls)
	}
}
